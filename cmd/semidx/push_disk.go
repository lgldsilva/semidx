package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// diskState is what the local disk says about one indexed path.
type diskState int

const (
	stateGone    diskState = iota // proven absent (or no longer a file)
	statePresent                  // a file is still there
	stateUnknown                  // the check itself failed
)

// diskView answers whether files exist from directory listings, each read once,
// so checking many paths does not cost a disk access per path. Listings also
// give the exact spelling of names, which a lookup hides on filesystems that
// ignore case.
type diskView struct {
	dirs map[string]dirListing
}

type dirListing struct {
	state  diskState // whether the directory itself is there
	lookup bool      // it cannot be listed: look its names up one by one
	names  map[string]fs.FileMode
}

func newDiskView() *diskView { return &diskView{dirs: map[string]dirListing{}} }

// file checks rel under root without following a final symlink. Only an
// explicit absence counts as gone: a permission or I/O error proves nothing.
func (v *diskView) file(root, rel string) diskState {
	local := filepath.FromSlash(rel)
	if !filepath.IsLocal(local) {
		return stateUnknown
	}
	mode, state := v.entry(root, filepath.Clean(local))
	if state == statePresent && mode.IsDir() {
		return stateGone
	}
	return state
}

// indexed is file for an indexed path, which may also name an archive entry
// ("lib.jar!A.class", as alive as its archive) or a git-history document
// ("git:<sha>", which never was a file on disk).
func (v *diskView) indexed(root, path string) diskState {
	if strings.HasPrefix(path, "git:") {
		return stateUnknown
	}
	state := v.file(root, path)
	if owner, _, isEntry := strings.Cut(path, "!"); isEntry && owner != "" && state == stateGone {
		return v.file(root, owner)
	}
	return state
}

func (v *diskView) entry(root, rel string) (fs.FileMode, diskState) {
	dir := v.list(root, filepath.Dir(rel))
	if dir.state != statePresent {
		return 0, dir.state
	}
	if dir.lookup {
		return lookUp(filepath.Join(root, rel))
	}
	mode, ok := dir.names[filepath.Base(rel)]
	if !ok {
		return 0, stateGone
	}
	return mode, statePresent
}

func (v *diskView) list(root, rel string) dirListing {
	path := filepath.Join(root, rel)
	if listing, ok := v.dirs[path]; ok {
		return listing
	}
	listing := v.read(root, rel, path)
	v.dirs[path] = listing
	return listing
}

func (v *diskView) read(root, rel, path string) dirListing {
	if rel != "." {
		mode, state := v.entry(root, rel)
		if state != statePresent {
			return dirListing{state: state}
		}
		if mode.IsRegular() {
			return dirListing{state: stateGone} // a file took the directory's place
		}
	}
	entries, err := os.ReadDir(path)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return dirListing{state: statePresent, lookup: true}
	case err != nil: // includes a link to an absent volume
		return dirListing{state: stateUnknown}
	}
	names := make(map[string]fs.FileMode, len(entries))
	for _, e := range entries {
		names[e.Name()] = e.Type()
	}
	return dirListing{state: statePresent, names: names}
}

func lookUp(path string) (fs.FileMode, diskState) {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		return info.Mode(), statePresent
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return 0, stateGone
	default:
		return 0, stateUnknown
	}
}
