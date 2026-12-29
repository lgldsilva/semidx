package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lgldsilva/semidx/pkg/client"
)

// maxListedPaths caps how many paths a push notice names without --verbose.
const maxListedPaths = 5

// diskState is what the local disk says about one indexed path.
type diskState int

const (
	stateGone    diskState = iota // proven absent (or no longer a file)
	statePresent                  // a file is still there
	stateUnknown                  // the check itself failed
)

// fileState checks rel under root without following a final symlink. Only an
// explicit "does not exist" counts as gone: a permission or I/O error proves
// nothing.
func fileState(root, rel string) diskState {
	local := filepath.FromSlash(rel)
	if !filepath.IsLocal(local) {
		return stateUnknown
	}
	info, err := os.Lstat(filepath.Join(root, local))
	switch {
	case err == nil && info.IsDir():
		return stateGone
	case err == nil:
		return statePresent
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return stateGone
	default:
		return stateUnknown
	}
}

// indexedState is fileState for an indexed path, which may also name an archive
// entry ("lib.jar!A.class", as alive as its archive) or a git-history document
// ("git:<sha>", which never was a file on disk).
func indexedState(root, path string) diskState {
	if strings.HasPrefix(path, "git:") {
		return stateUnknown
	}
	state := fileState(root, path)
	if owner, _, isEntry := strings.Cut(path, "!"); isEntry && owner != "" && state == stateGone {
		return fileState(root, owner)
	}
	return state
}

// excludedByRule reports whether the scan left an indexed path (or the archive
// holding it) out because of an exclusion rule.
func (p *pusher) excludedByRule(path string) bool {
	rel := filepath.ToSlash(path)
	if fileState(p.tgt.indexPath, rel) != statePresent {
		rel, _, _ = strings.Cut(rel, "!")
	}
	return p.scan.Excludes(rel)
}

// confirmDeleted narrows the server's "deleted" list to paths proven gone from
// disk or proven excluded by a scan rule (a newly ignored file must leave the
// index), and reports the ones it keeps. The server lists everything absent from
// the inventory it received, but a path can be absent because it was unreadable,
// cut by --max-files, under an inaccessible directory or relative to another
// root. The check is done here so it also protects indexes on servers that
// predate it.
func (p *pusher) confirmDeleted(diff *client.DiffResponse, hashes map[string]string) []string {
	if len(diff.Deleted) == 0 {
		return nil
	}
	var gone, excluded, present, unknown, elsewhere []string
	renamed := p.caseRenames(diff.Deleted, hashes)
	for _, path := range diff.Deleted {
		switch state := indexedState(p.tgt.indexPath, path); {
		case state == stateGone || renamed[path]:
			gone = append(gone, path)
		case state == stateUnknown:
			unknown = append(unknown, path)
		case p.excludedByRule(path):
			excluded = append(excluded, path)
		case !p.unread[path]: // unread files were already reported
			present = append(present, path)
		}
	}
	if len(gone) > 0 && !p.rootStillThere() {
		unknown, gone = append(unknown, gone...), nil
	}
	// An excluded path is on disk here, but the index may mean its namesake in a
	// parent, so it goes through the same check.
	gone, elsewhere = p.splitOtherRoots(append(gone, excluded...), len(diff.Stale) >= len(hashes))

	p.notice("Kept %d indexed files that are still on disk but not part of this push", present)
	p.notice("Kept %d indexed files whose absence could not be confirmed", unknown)
	p.notice("Kept %d indexed files that exist under a parent directory (the project was indexed from there)", elsewhere)
	return gone
}

// rootStillThere guards against the whole tree vanishing after the scan (an
// unmounted volume): "does not exist" is then no evidence of a removal.
func (p *pusher) rootStillThere() bool {
	for _, rel := range p.projectFiles {
		if fileState(p.tgt.indexPath, rel) == statePresent {
			return true
		}
	}
	return false
}

// caseRenames finds deleted paths that only seem present because the filesystem
// ignores case: the pushed inventory has the same file under another spelling.
func (p *pusher) caseRenames(deleted []string, hashes map[string]string) map[string]bool {
	byFold := make(map[string]string, len(hashes))
	for rel := range hashes {
		byFold[strings.ToLower(rel)] = rel
	}
	renamed := map[string]bool{}
	for _, path := range deleted {
		current, ok := byFold[strings.ToLower(path)]
		if !ok || !filepath.IsLocal(filepath.FromSlash(path)) {
			continue
		}
		before, errBefore := os.Lstat(filepath.Join(p.tgt.indexPath, filepath.FromSlash(path)))
		after, errAfter := os.Lstat(filepath.Join(p.tgt.indexPath, filepath.FromSlash(current)))
		if errBefore == nil && errAfter == nil && os.SameFile(before, after) {
			renamed[path] = true
		}
	}
	return renamed
}

// splitOtherRoots separates paths that are missing from the pushed directory's
// scan but exist under one of its parents, when the project was evidently indexed
// from that parent (pushing a subfolder under the whole project's --name).
func (p *pusher) splitOtherRoots(missing []string, nothingUnchanged bool) (gone, elsewhere []string) {
	roots := p.parentIndexRoots(missing, nothingUnchanged)
	for _, path := range missing {
		found := false
		for _, root := range roots {
			found = found || fileState(root, path) == statePresent
		}
		if found {
			elsewhere = append(elsewhere, path)
		} else {
			gone = append(gone, path)
		}
	}
	return gone, elsewhere
}

// parentIndexRoots returns the parents of the pushed directory the index looks
// relative to: an indexed path exists there and either lies inside the pushed
// directory or no pushed file matches the index. Without that evidence a common
// name in a parent (README.md) must not block a real deletion.
func (p *pusher) parentIndexRoots(missing []string, nothingUnchanged bool) []string {
	var roots []string
	for dir := p.tgt.indexPath; filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		parent := filepath.Dir(dir)
		prefix, err := filepath.Rel(parent, p.tgt.indexPath)
		if err != nil {
			continue
		}
		inside := filepath.ToSlash(prefix) + "/"
		for _, path := range missing {
			if (nothingUnchanged || strings.HasPrefix(filepath.ToSlash(path), inside)) &&
				fileState(parent, path) == statePresent {
				roots = append(roots, parent)
				break
			}
		}
	}
	return roots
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
