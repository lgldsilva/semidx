package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
// predate it.
func (p *pusher) confirmDeleted(ctx context.Context, diff *client.DiffResponse, hashes map[string]string) []string {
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
	gone, ambiguous := p.splitAmbiguousRoot(ctx, view, append(gone, excluded...), hashes)

	p.notice("Kept %d indexed files that are still on disk but not part of this push", present)
	p.notice("Kept %d indexed files whose absence could not be confirmed", unknown)
	p.notice("Kept %d indexed files this folder does not have but a parent folder does. "+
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
// path that a parent has is kept, with one exception: when it leads back into
// the pushed folder, to a file this push already covers, nothing is lost by
// deleting it. That exception does not hold once another indexed path points to
// the same parent.
func (p *pusher) splitAmbiguousRoot(ctx context.Context, view *diskView, missing []string, hashes map[string]string) (gone, ambiguous []string) {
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
			if view.file(parent, path) != statePresent {
				continue
			}
			inner, inside := strings.CutPrefix(filepath.ToSlash(path), filepath.ToSlash(prefix)+"/")
			if inside && p.covers(inner, hashes) {
				covered = append(covered, path)
				continue
			}
			confirmed = confirmed || !inside
			kept[path] = filepath.Join(parent, path)
		}
		if confirmed {
			for _, path := range covered {
				kept[path] = filepath.Join(parent, path)
			}
		}
	}
	for _, path := range missing {
		if where, ok := kept[path]; ok {
			ambiguous = append(ambiguous, path+" (found at "+where+")")
		} else {
			gone = append(gone, path)
		}
	}
	return gone, ambiguous
}

// covers reports whether this push already decided about the slash path rel: it
// is in the inventory or a rule excludes it.
func (p *pusher) covers(rel string, hashes map[string]string) bool {
	_, pushed := hashes[filepath.FromSlash(rel)]
	return pushed || p.scan.Excludes(rel)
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

// deletionFailure turns deletions the server reported as failed into an error,
// so the command does not end as a success.
func deletionFailure(requested, deleted, serverErrors int) error {
	if serverErrors == 0 || deleted >= requested {
		return nil
	}
	return fmt.Errorf("the server failed to delete %d of %d files from the index; run push again", requested-deleted, requested)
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
