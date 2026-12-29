package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestDiskViewStates(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTree(t, root, "a.md", "dir/b.md", "real/c.md")
	for link, target := range map[string]string{"link": "real", "dangling": "absent"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	view := newDiskView()
	for rel, want := range map[string]diskState{
		"a.md": statePresent, "dir/b.md": statePresent, "link/c.md": statePresent, "dangling": statePresent,
		"x.md": stateGone, "dir": stateGone, "a.md/x": stateGone, "no/such/x.md": stateGone,
		"../a.md": stateUnknown, "dangling/x.md": stateUnknown, // the volume behind the link may be away
	} {
		if got := view.file(root, rel); got != want {
			t.Errorf("file(%q) = %d, want %d", rel, got, want)
		}
	}
	if got := newDiskView().file(filepath.Join(root, "absent"), "a.md"); got != stateUnknown {
		t.Errorf("missing root = %d, want unknown", got)
	}
}

// A directory that can be entered but not listed still answers for its files.
func TestDiskViewUnlistableDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTree(t, root, "dir/a.md")
	deny(t, root, "dir")
	if err := os.Chmod(filepath.Join(root, "dir"), 0o100); err != nil {
		t.Fatal(err)
	}
	view := newDiskView()
	if a, x := view.file(root, "dir/a.md"), view.file(root, "dir/x.md"); a != statePresent || x != stateGone {
		t.Errorf("a.md = %d, x.md = %d; want present and gone", a, x)
	}
}

// On a filesystem that ignores case a lookup finds the old spelling; the listing
// shows it is gone.
func TestDiskViewUsesListedSpelling(t *testing.T) {
	t.Parallel()
	view := newDiskView()
	view.dirs["root"] = dirListing{state: statePresent, names: map[string]fs.FileMode{"readme.md": 0}}
	if got := view.file("root", "README.md"); got != stateGone {
		t.Errorf("README.md = %d, want gone", got)
	}
}

func TestDiskViewReadsEachDirectoryOnce(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTree(t, root, "dir/a.md")
	view := newDiskView()
	view.file(root, "dir/a.md")
	mustRemove(t, root, "dir") // a second read would notice
	for i := range 1000 {
		if got := view.file(root, fmt.Sprintf("dir/%d.md", i)); got != stateGone {
			t.Fatalf("file = %d", got)
		}
	}
	if got := view.file(root, "dir/a.md"); got != statePresent || len(view.dirs) != 2 {
		t.Errorf("state = %d with %d listings, want the cached answer from 2", got, len(view.dirs))
	}
}
