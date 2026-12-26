package projectref

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lgldsilva/semidx/internal/store"
)

func TestMissingDirectoryAvoidsGitProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX git stub")
	}
	dir := installGitProbe(t)
	marker := filepath.Join(dir, "probed")
	t.Chdir(dir)
	projects := []store.Project{{ID: 1, Name: "bench"}, {ID: 2, Name: "other", Identity: "path:" + filepath.Join(dir, "missing")}}
	db := &memIndex{projects: projects}
	for _, ref := range []string{"bench", "missing"} {
		want := 1
		if ref == "missing" {
			want = 2
		}
		got, err := Resolve(t.Context(), db, ref)
		if err != nil || got == nil || got.ID != want {
			t.Fatalf("Resolve(%s): %v, %v", ref, got, err)
		}
		got, err = ResolveInList(t.Context(), ref, "", projects)
		if err != nil || got == nil || got.ID != want {
			t.Fatalf("ResolveInList(%s): %v, %v", ref, got, err)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unexpected Git probe for missing directory: %v", err)
	}
	if err := os.Mkdir("bench", 0700); err != nil {
		t.Fatal(err)
	}
	assertFreshProbe(t, marker, func() (*store.Project, error) {
		return Resolve(t.Context(), db, "bench")
	})
	assertFreshProbe(t, marker, func() (*store.Project, error) {
		return ResolveInList(t.Context(), "bench", "", projects)
	})
}

func assertFreshProbe(t *testing.T, marker string, resolve func() (*store.Project, error)) {
	t.Helper()
	got, err := resolve()
	if err != nil || got == nil || got.ID != 1 {
		t.Fatalf("resolve after directory appeared: %v, %v", got, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatalf("expected a new Git probe after directory appeared: %v", err)
	}
}

func installGitProbe(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "probed")
	t.Setenv("PROBE_LOG", marker)
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho called >> \"$PROBE_LOG\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPathReferencesKeepGitProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX git stub")
	}
	dir := installGitProbe(t)
	t.Chdir(dir)
	if err := os.Symlink("../missing-target", "link"); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"../missing", "-option", "~home", "."} {
		if missingProjectName(ref) {
			t.Errorf("unexpected shortcut for %q", ref)
		}
	}
	for _, ref := range []string{"nested/missing", filepath.Join(dir, "absent"), "link"} {
		gitInfoForRef(t.Context(), ref)
		if err := os.Remove(filepath.Join(dir, "probed")); err != nil {
			t.Errorf("expected original Git lookup for %q: %v", ref, err)
		}
	}
}
