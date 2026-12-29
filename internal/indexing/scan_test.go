package indexing

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// denyDir drops every permission on dir until the test ends.
func denyDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := os.ReadDir(dir); err == nil {
		t.Skip("permissions are not enforced here")
	}
}

func TestScanProjectReportsUnreadableAndTotal(t *testing.T) {
	root := t.TempDir()
	newGitRepo(t, root)
	write(t, filepath.Join(root, ".gitignore"), "data/\n")
	for _, rel := range []string{"a.md", "b.md", "locked/c.md", "data/d.md", "vendor/v.md"} {
		write(t, filepath.Join(root, rel), rel)
	}
	for _, dir := range []string{"locked", "data", "vendor"} { // only locked is ours to miss
		denyDir(t, filepath.Join(root, dir))
	}
	res, err := ScanProject(root, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 || res.Total != 2 || !slices.Equal(res.Unreadable, []string{"locked"}) {
		t.Errorf("ScanProject = %+v, want 1 of 2 files and locked unreadable", res)
	}
}

func TestScanProjectMissingRootIsUnreadable(t *testing.T) {
	res, err := ScanProject(filepath.Join(t.TempDir(), "absent"), 0)
	if err != nil || !slices.Equal(res.Unreadable, []string{"."}) {
		t.Errorf("ScanProject = %+v, %v; want the root reported unreadable", res, err)
	}
}

func TestUnderAny(t *testing.T) {
	for _, tc := range []struct {
		dirs []string
		rel  string
		want bool
	}{
		{nil, "a", false},
		{[]string{"."}, "a", true},
		{[]string{"sub"}, "sub", true},
		{[]string{"sub"}, "sub/a", true},
		{[]string{"sub"}, "subway/a", false},
	} {
		if got := underAny(tc.dirs, tc.rel); got != tc.want {
			t.Errorf("underAny(%v, %q) = %v", tc.dirs, tc.rel, got)
		}
	}
}

// TestDocsUnreadableDirKeepsStoredFiles is a regression test: the walk ignored
// access errors, so the inventory looked complete and everything under an
// inaccessible directory was pruned.
func TestDocsUnreadableDirKeepsStoredFiles(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"a.md", "gone.md", "sub/c.md"} {
		write(t, filepath.Join(root, rel), rel)
	}
	st, pid := docsTestStore(t)
	docsIndex(t, st, pid, root)
	if err := os.Remove(filepath.Join(root, "gone.md")); err != nil {
		t.Fatal(err)
	}
	denyDir(t, filepath.Join(root, "sub"))
	docsIndex(t, st, pid, root)
	got := storedHashes(t, st, pid)
	if _, ok := got["sub/c.md"]; !ok {
		t.Errorf("sub/c.md pruned although its directory was only inaccessible: %v", got)
	}
	if _, ok := got["gone.md"]; ok {
		t.Errorf("gone.md still indexed: %v", got)
	}
}

func TestDocsMissingRootKeepsStoredFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mount")
	write(t, filepath.Join(root, "a.md"), "a")
	st, pid := docsTestStore(t)
	docsIndex(t, st, pid, root)
	if err := os.Rename(root, root+".away"); err != nil {
		t.Fatal(err)
	}
	docsIndex(t, st, pid, root)
	if got := storedHashes(t, st, pid); len(got) != 1 {
		t.Errorf("stored = %v, want a.md kept while the root is missing", got)
	}
}

// TestWorktreeUnreadableDirKeepsManifest is the git counterpart: the replaced
// worktree manifest dropped the files under the directory and pruned them.
func TestWorktreeUnreadableDirKeepsManifest(t *testing.T) {
	ctx := context.Background()
	st, pid := newWorktreeTestStore(t)
	root := t.TempDir()
	for _, rel := range []string{"a.go", "gone.go", "sub/c.go"} {
		write(t, filepath.Join(root, rel), "package a\n// "+rel+"\n")
	}
	if _, err := worktreeIndexer(st, &fakeEmbedder{}).IndexProject(ctx, pid, root, "m", 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "gone.go")); err != nil {
		t.Fatal(err)
	}
	denyDir(t, filepath.Join(root, "sub"))
	if _, err := worktreeIndexer(st, &fakeEmbedder{}).IndexProject(ctx, pid, root, "m", 0); err != nil {
		t.Fatal(err)
	}
	if got := worktreePaths(t, st, pid); !got["a.go"] || !got["sub/c.go"] || got["gone.go"] {
		t.Errorf("worktree paths = %v, want a.go and sub/c.go only", got)
	}
}

func TestGitIgnoredPathsFailureIsNotProof(t *testing.T) {
	root := t.TempDir()
	if got, err := gitIgnoredPaths(root, []string{"a.md"}); err != nil || len(got) != 0 {
		t.Errorf("outside a repository = %v, %v; want no rules and no error", got, err)
	}
	newGitRepo(t, root)
	if got, err := gitIgnoredPaths(root, []string{"a.md"}); err != nil || len(got) != 0 {
		t.Errorf("nothing ignored = %v, %v; want no error", got, err)
	}
	write(t, filepath.Join(root, "a.md"), "a")
	write(t, filepath.Join(root, ".gitignore"), "a.md\n")
	if res, err := ScanProject(root, 0); err != nil || res.IgnoreErr != nil || !res.Excludes("a.md") {
		t.Errorf("ScanProject = %+v, %v; want a.md proven ignored", res, err)
	}
	write(t, filepath.Join(root, ".git", "config"), "broken [\n")
	if res, err := ScanProject(root, 0); err != nil || res.IgnoreErr == nil || res.Excludes("a.md") {
		t.Errorf("ScanProject = %+v, %v; want the failure reported and a.md not excluded", res, err)
	}
}

// TestIndexKeepsFilesDroppedByPartialIgnoreRules is a regression test: with a
// nested .gitignore unreadable, git lists sub/keep.md as ignored although that
// file re-includes it, and the local index pruned it.
func TestIndexKeepsFilesDroppedByPartialIgnoreRules(t *testing.T) {
	setup := func(t *testing.T) string {
		root := t.TempDir()
		newGitRepo(t, root)
		write(t, filepath.Join(root, ".gitignore"), "*.md\n")
		write(t, filepath.Join(root, "sub", ".gitignore"), "!keep.md\n")
		for _, rel := range []string{"a.go", "gone.go", "sub/keep.md"} {
			write(t, filepath.Join(root, rel), "package a\n// "+rel+"\n")
		}
		return root
	}
	damage := func(t *testing.T, root string) {
		if err := os.Remove(filepath.Join(root, "gone.go")); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "sub", ".gitignore")
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
		if _, err := os.ReadFile(path); err == nil {
			t.Skip("permissions are not enforced here")
		}
	}
	check := func(t *testing.T, got map[string]bool) {
		if !got["a.go"] || !got["sub/keep.md"] || got["gone.go"] {
			t.Errorf("indexed = %v, want a.go and sub/keep.md only", got)
		}
	}
	t.Run("docs", func(t *testing.T) {
		root := setup(t)
		st, pid := docsTestStore(t)
		docsIndex(t, st, pid, root)
		damage(t, root)
		docsIndex(t, st, pid, root)
		got := map[string]bool{}
		for path := range storedHashes(t, st, pid) {
			got[path] = true
		}
		check(t, got)
	})
	t.Run("worktree", func(t *testing.T) {
		root := setup(t)
		st, pid := newWorktreeTestStore(t)
		for run := range 2 {
			if run == 1 {
				damage(t, root)
			}
			if _, err := worktreeIndexer(st, &fakeEmbedder{}).IndexProject(context.Background(), pid, root, "m", 0); err != nil {
				t.Fatal(err)
			}
		}
		check(t, worktreePaths(t, st, pid))
	})
}

// TestScanAppliesRulesAroundSubmodules: only registered submodules decide about
// their own files, at any depth; a loose clone obeys the repository it sits in.
func TestScanAppliesRulesAroundSubmodules(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{
			"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "protocol.file.allow=always"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	base := t.TempDir()
	repo := func(name, ignore, submodule string) string {
		dir := filepath.Join(base, name)
		write(t, filepath.Join(dir, name+".md"), name)
		write(t, filepath.Join(dir, ".gitignore"), ignore)
		git(dir, "init", "-q")
		if submodule != "" {
			git(dir, "submodule", "add", "-q", filepath.Join(base, submodule), "deps/"+submodule)
		}
		git(dir, "add", ".")
		git(dir, "commit", "-qm", "init")
		return dir
	}
	repo("inner", "i.md\n", "")
	repo("lib", "l.md\n", "inner")
	root := repo("app", "o.md\nscratch/\n", "lib")
	git(root, "submodule", "update", "-q", "--init", "--recursive")
	for _, dir := range []string{".", "deps/lib", "deps/lib/deps/inner", "loose", "scratch"} {
		for _, name := range []string{"o.md", "l.md", "i.md"} {
			write(t, filepath.Join(root, dir, name), name)
		}
	}
	for _, clone := range []string{"loose", "scratch"} {
		git(filepath.Join(root, clone), "init", "-q")
	}
	got, scan, ok := projectInventory(root)
	if !ok || scan.IgnoreErr != nil {
		t.Fatalf("scan = %+v", scan)
	}
	slices.Sort(got)
	want := []string{
		"app.md", "deps/lib/deps/inner/inner.md", "deps/lib/deps/inner/l.md", "deps/lib/deps/inner/o.md",
		"deps/lib/i.md", "deps/lib/lib.md", "deps/lib/o.md", "i.md", "l.md", "loose/i.md", "loose/l.md",
	}
	if !slices.Equal(got, want) {
		t.Errorf("inventory = %v\nwant %v", got, want)
	}
}

// TestScanAppliesPrivateRulesOfLooseClone: what a clone excludes only in its own
// .git/info/exclude stays out, with or without submodules around, and what the
// outer repository ignores stays out too.
func TestScanAppliesPrivateRulesOfLooseClone(t *testing.T) {
	root := t.TempDir()
	newGitRepo(t, root)
	write(t, filepath.Join(root, ".gitignore"), "outer.md\n")
	for _, clone := range []string{"loose", "loose/deep"} {
		write(t, filepath.Join(root, clone, "a.md"), "a")
		newGitRepo(t, filepath.Join(root, clone))
		write(t, filepath.Join(root, clone, ".git", "info", "exclude"), "private.md\n")
	}
	for _, dir := range []string{".", "loose", "loose/deep"} {
		for _, name := range []string{"a.md", "outer.md", "private.md"} {
			write(t, filepath.Join(root, dir, name), name)
		}
	}
	got, scan, ok := projectInventory(root)
	if !ok || scan.IgnoreErr != nil {
		t.Fatalf("scan = %+v", scan)
	}
	slices.Sort(got)
	if want := []string{"a.md", "loose/a.md", "loose/deep/a.md", "private.md"}; !slices.Equal(got, want) {
		t.Errorf("inventory = %v, want %v", got, want)
	}
}

// TestScanKeepsDirWhoseExclusionIsUnproven is a regression test: with both a
// nested .gitignore and a directory it re-includes unreadable, git answered that
// the directory is ignored and the local index pruned what it held.
func TestScanKeepsDirWhoseExclusionIsUnproven(t *testing.T) {
	root := t.TempDir()
	newGitRepo(t, root)
	write(t, filepath.Join(root, ".gitignore"), "deep/\n")
	write(t, filepath.Join(root, "sub", ".gitignore"), "!deep/\n")
	write(t, filepath.Join(root, "a.md"), "a")
	write(t, filepath.Join(root, "sub", "deep", "b.md"), "b")
	st, pid := docsTestStore(t)
	docsIndex(t, st, pid, root)
	rules := filepath.Join(root, "sub", ".gitignore")
	if err := os.Chmod(rules, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rules, 0o644) })
	denyDir(t, filepath.Join(root, "sub", "deep"))
	docsIndex(t, st, pid, root)
	if got := storedHashes(t, st, pid); len(got) != 2 {
		t.Errorf("stored = %v, want sub/deep/b.md kept", got)
	}
}
