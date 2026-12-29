package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lgldsilva/semidx/internal/gitmeta"
	"github.com/lgldsilva/semidx/pkg/client"
)

// maxListedPaths caps how many paths a push notice names without --verbose.
const maxListedPaths = 5

// confirmDeleted narrows the server's "deleted" list to paths proven gone from
// disk or proven excluded by a scan rule (a newly ignored file must leave the
// index), and reports the ones it keeps. The server lists everything absent from
// the inventory it received, but a path can be absent because it was unreadable,
// cut by --max-files, under an inaccessible directory or relative to another
// root. The check is done here so it also protects indexes on servers that
// predate it. contents holds the files whose text this push can send.
func (p *pusher) confirmDeleted(ctx context.Context, diff *client.DiffResponse, contents map[string]string) []string {
	if len(diff.Deleted) == 0 {
		return nil
	}
	var gone, excluded, present, unknown []string
	view, root := newDiskView(), p.tgt.indexPath
	for _, path := range diff.Deleted {
		switch state := view.indexed(root, path); {
		case state == stateGone:
			gone = append(gone, path)
		case state == stateUnknown:
			unknown = append(unknown, path)
		case p.excludedByRule(view, path):
			excluded = append(excluded, path)
		case !p.unread[path]: // unread files were already reported
			present = append(present, path)
		}
	}
	if len(gone) > 0 && !p.rootStillThere(view) {
		unknown, gone = append(unknown, gone...), nil
	}
	// An excluded path is on disk here, but the index may mean its namesake in a
	// parent, so it goes through the same check.
	gone, ambiguous := p.splitAmbiguousRoot(ctx, view, append(gone, excluded...), p.searchable(diff.Stale, contents))

	p.notice("Kept %d indexed files that are still on disk but not part of this push", present)
	p.notice("Kept %d indexed files whose absence could not be confirmed", unknown)
	p.notice("Kept %d indexed files this folder does not have but a parent folder has or may have. "+
		"If the project was indexed from the parent, push from there; if it is only this folder, "+
		"delete the project on the server (admin UI or API) and push again", ambiguous)
	return gone
}

// excludedByRule reports whether the scan left an indexed path (or the archive
// holding it) out because of an exclusion rule.
func (p *pusher) excludedByRule(view *diskView, path string) bool {
	rel := filepath.ToSlash(path)
	if view.file(p.tgt.indexPath, rel) != statePresent {
		rel, _, _ = strings.Cut(rel, "!")
	}
	return p.scan.Excludes(rel)
}

// rootStillThere guards against the whole tree vanishing (an unmounted volume):
// "does not exist" is then no evidence of a removal. A pushed file must still be
// there or, when nothing was pushed, the folder must hold something.
func (p *pusher) rootStillThere(view *diskView) bool {
	for _, rel := range p.projectFiles {
		if view.file(p.tgt.indexPath, rel) == statePresent {
			return true
		}
	}
	return len(p.projectFiles) == 0 && len(view.list(p.tgt.indexPath, ".").names) > 0
}

// splitAmbiguousRoot holds back deletions when the index may be relative to a
// parent of the pushed folder (a subfolder pushed under the whole project's
// --name). The root of a git repository is never ambiguous. Otherwise a missing
// path that a parent has, or that cannot be checked there, is kept, unless it
// leads back into the pushed folder: to a file a rule excludes, or to one that
// stays searchable under its new path. The latter does not hold once another
// indexed path points to the same parent.
func (p *pusher) splitAmbiguousRoot(ctx context.Context, view *diskView, missing []string, searchable map[string]bool) (gone, ambiguous []string) {
	parents := p.possibleRoots(ctx)
	kept := make(map[string]string, len(missing)) // path -> where a parent has it
	for _, parent := range parents {
		prefix, err := filepath.Rel(parent, p.tgt.indexPath)
		if err != nil {
			continue
		}
		var covered []string
		confirmed := false
		for _, path := range missing {
			state := view.file(parent, path)
			if state == stateGone {
				continue
			}
			inner, inside := strings.CutPrefix(filepath.ToSlash(path), filepath.ToSlash(prefix)+"/")
			if inside && p.scan.Excludes(inner) {
				continue
			}
			if inside && searchable[inner] {
				covered = append(covered, path)
				continue
			}
			confirmed = confirmed || !inside
			kept[path] = "found at " + filepath.Join(parent, path)
			if state == stateUnknown {
				kept[path] = "could not check " + filepath.Join(parent, path)
			}
		}
		if confirmed {
			for _, path := range covered {
				kept[path] = "found at " + filepath.Join(parent, path)
			}
		}
	}
	for _, path := range missing {
		if where, ok := kept[path]; ok {
			ambiguous = append(ambiguous, path+" ("+where+")")
		} else {
			gone = append(gone, path)
		}
	}
	return gone, ambiguous
}

// searchable returns the slash paths whose current content the index has or gets
// from this push. A file that is only in the inventory (binary, so its content is
// dropped) is not one of them.
func (p *pusher) searchable(stale []string, contents map[string]string) map[string]bool {
	out := make(map[string]bool, len(p.projectFiles))
	for _, rel := range p.projectFiles {
		out[filepath.ToSlash(rel)] = true
	}
	for _, rel := range stale {
		_, sent := contents[rel]
		out[filepath.ToSlash(rel)] = sent
	}
	return out
}

// possibleRoots lists the parents the project may have been indexed from: none
// for the root of a git repository, those up to that root for a folder inside
// one, and every parent outside git.
func (p *pusher) possibleRoots(ctx context.Context) []string {
	if p.tgt.sourceType == "git" {
		return nil
	}
	top, _ := os.Stat(gitmeta.Resolve(ctx, p.tgt.indexPath).Toplevel)
	var roots []string
	for dir := p.tgt.indexPath; filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); top != nil && err == nil && os.SameFile(info, top) {
			break
		}
		roots = append(roots, filepath.Dir(dir))
	}
	return roots
}

// errNotDeleted marks removals the server reported as failed.
var errNotDeleted = errors.New("the server failed to delete")

// deletionFailure turns removals the server reported as failed into an error, so
// the command does not end as a success. Sending a file without content also
// asks for a removal; send keeps those in requests of their own.
func deletionFailure(batch []client.BatchFile, deletions []string, indexed, deleted, serverErrors int) error {
	requested := len(deletions)
	if len(batch) > 0 && isBlank(batch[0]) {
		requested, deleted = len(batch), indexed
	}
	if serverErrors == 0 || deleted >= requested {
		return nil
	}
	return fmt.Errorf("%w %d of %d files from the index; run push again", errNotDeleted, requested-deleted, requested)
}

// isBlank reports whether the server removes the file instead of indexing it.
func isBlank(f client.BatchFile) bool {
	return len(f.Chunks) == 0 && strings.TrimSpace(f.Content) == ""
}

// send pushes the batch and the deletions. Files without content go in a request
// of their own: the server only counts errors, and a failed removal must not be
// mistaken for a file it could not index.
func (p *pusher) send(ctx context.Context, batch []client.BatchFile, deletions []string) error {
	push := p.pushAsync
	if p.sync {
		push = p.pushSync
	}
	var filled, blank []client.BatchFile
	for _, f := range batch {
		if isBlank(f) {
			blank = append(blank, f)
		} else {
			filled = append(filled, f)
		}
	}
	// Emptied files go first: the last request sets the project's status, which is
	// where indexing errors show.
	var err error
	if len(blank) > 0 {
		err = push(ctx, blank, nil, time.Now())
	}
	if len(filled) == 0 && len(deletions) == 0 || err != nil && !errors.Is(err, errNotDeleted) {
		return err
	}
	return errors.Join(err, push(ctx, filled, deletions, time.Now()))
}

// reportUnread tells the user which files could not be read; their indexed
// version, if any, is kept.
func (p *pusher) reportUnread() {
	paths := make(map[string]string, len(p.unread))
	for rel := range p.unread {
		paths[rel] = ""
	}
	p.notice("Could not read %d files; their indexed version is kept", sortedPaths(paths))
}

// notice prints a warning about paths, naming a few of them (all with --verbose).
func (p *pusher) notice(format string, paths []string) {
	if len(paths) == 0 {
		return
	}
	shown, more := paths, ""
	if !p.verbose && len(paths) > maxListedPaths {
		shown, more = paths[:maxListedPaths], ", ..."
	}
	fmt.Fprintf(os.Stderr, "[warn] "+format+": %s%s\n", len(paths), strings.Join(shown, ", "), more)
}
