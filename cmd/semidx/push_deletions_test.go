package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/lgldsilva/semidx/internal/clientconfig"
	"github.com/lgldsilva/semidx/internal/config"
	"github.com/lgldsilva/semidx/internal/embed"
	"github.com/lgldsilva/semidx/internal/gitenv"
	"github.com/lgldsilva/semidx/internal/indexing"
)

// pushServer reproduces the server's files/diff and files/batch contract:
// whatever is indexed and absent from the inventory is reported as deleted, and
// every requested deletion is obeyed.
type pushServer struct {
	mu    sync.Mutex
	index map[string]string // path -> hash
	*httptest.Server
}

func newPushServer(t *testing.T) *pushServer {
	t.Helper()
	s := &pushServer{index: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/projects", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":1,"name":"p"}`)
	})
	mux.HandleFunc("POST /api/v1/projects/p/files/diff", s.diff)
	mux.HandleFunc("POST /api/v1/projects/p/files/batch", s.batch)
	mux.HandleFunc("GET /api/v1/projects/p/jobs/1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":1,"status":"succeeded"}`)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *pushServer) diff(w http.ResponseWriter, r *http.Request) {
	var body struct{ Files map[string]string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	stale, deleted := []string{}, []string{}
	for path, hash := range body.Files {
		if s.index[path] != hash {
			stale = append(stale, path)
		}
	}
	for path := range s.index {
		if _, ok := body.Files[path]; !ok {
			deleted = append(deleted, path)
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"stale": stale, "deleted": deleted})
}

func (s *pushServer) batch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Files  []struct{ Path, Content string }
		Delete []string
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, path := range body.Delete {
		delete(s.index, path)
	}
	for _, f := range body.Files {
		s.index[f.Path] = indexing.ContentHash([]byte(f.Content))
	}
	if r.URL.Query().Get("sync") != "true" {
		w.WriteHeader(http.StatusAccepted)
	}
	_, _ = io.WriteString(w, `{"job_id":1,"status":"queued"}`)
}

func (s *pushServer) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.index))
	for path := range s.index {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func (s *pushServer) want(t *testing.T, paths ...string) {
	t.Helper()
	sort.Strings(paths)
	if got := s.paths(); !slices.Equal(got, paths) {
		t.Errorf("indexed paths = %v, want %v", got, paths)
	}
}

type constEmbedder struct{ fakeDimsEmbedder }

func (*constEmbedder) Embed(_ context.Context, _ string, in ...string) ([][]float32, error) {
	out := make([][]float32, len(in))
	for i := range out {
		out[i] = []float32{1, 0, 0}
	}
	return out, nil
}

var _ embed.Embedder = (*constEmbedder)(nil)

func (s *pushServer) push(t *testing.T, root string, args ...string) {
	t.Helper()
	d := &deps{
		cfg:       &config.Config{},
		client:    &clientconfig.Config{ServerURL: s.URL, Token: "tok"},
		emb:       &constEmbedder{fakeDimsEmbedder{dims: 3}},
		useRemote: true,
	}
	c := newPushCmd(d)
	c.SetContext(context.Background())
	c.SetArgs(append([]string{"--project", root, "--name", "p"}, args...))
	if err := c.Execute(); err != nil {
		t.Fatalf("push %v: %v", args, err)
	}
}

func writeTree(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, rel := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("content of "+rel+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func writeRaw(t *testing.T, content, root, rel string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustRemove(t *testing.T, elem ...string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(elem...)); err != nil {
		t.Fatal(err)
	}
}

// deny drops every permission on path until the test ends.
func deny(t *testing.T, elem ...string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	path := filepath.Join(elem...)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, info.Mode()) })
	if _, err := os.Open(path); err == nil {
		t.Skip("permissions are not enforced here")
	}
}

// pushModes are the transports a deletion can travel through. The batched ones
// use one file per request.
var pushModes = map[string][]string{
	"async":           nil,
	"async-batched":   {"--batch-size", "1"},
	"sync":            {"--sync"},
	"sync-batched":    {"--sync", "--batch-size", "1"},
	"embedded-async":  {"--embed-locally", "--batch-size", "1"},
	"embedded-sync":   {"--embed-locally", "--sync"},
	"embedded-single": {"--embed-locally"},
}

// TestPushDeletesOnlyWhatLeftTheDisk is a regression test: whatever was missing
// from the inventory (unreadable, truncated, under an inaccessible directory)
// was deleted from the server's index although it was still on disk. Each case
// also removes gone.md for real, which must still be deleted.
func TestPushDeletesOnlyWhatLeftTheDisk(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		before func(t *testing.T, root string)
		args   []string
	}{
		"plain removal":          {},
		"unreadable file":        {before: func(t *testing.T, root string) { deny(t, root, "b.md") }},
		"unreadable directory":   {before: func(t *testing.T, root string) { deny(t, root, "sub") }},
		"truncated by max files": {args: []string{"--max-files", "1"}},
	}
	for name, tc := range cases {
		for mode, modeArgs := range pushModes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				s, root := newPushServer(t), t.TempDir()
				writeTree(t, root, "a.md", "b.md", "gone.md", "sub/c.md", "sub/deep/d.md")
				s.push(t, root)
				s.want(t, "a.md", "b.md", "gone.md", "sub/c.md", "sub/deep/d.md")

				mustRemove(t, root, "gone.md")
				writeTree(t, root, "a2.md")
				if tc.before != nil {
					tc.before(t, root)
				}
				s.push(t, root, slices.Concat(modeArgs, tc.args)...)
				want := []string{"a.md", "b.md", "sub/c.md", "sub/deep/d.md"}
				if tc.args == nil {
					want = append(want, "a2.md")
				}
				s.want(t, want...)
			})
		}
	}
}

func TestPushDeletesRemovedAndReplacedDirectories(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), t.TempDir()
	writeTree(t, root, "a.md", "old/x.md", "swap.md/y.md", "file.md")
	s.push(t, root)
	mustRemove(t, root, "old")
	mustRemove(t, root, "swap.md") // directory becomes a file
	mustRemove(t, root, "file.md") // file becomes a directory
	writeTree(t, root, "swap.md", "file.md/z.md")
	s.push(t, root)
	s.want(t, "a.md", "swap.md", "file.md/z.md")
}

// TestPushDropsWhatAnIgnoreRuleExcludes: a file that a rule now excludes leaves
// the index although it is still on disk (it may be a secret), but only when the
// rules were fully applied. The other files must survive whatever hides them.
func TestPushDropsWhatAnIgnoreRuleExcludes(t *testing.T) {
	t.Parallel()
	all := []string{"a.md", "b.md", "notes.md", "sub/c.md", "sub/deep/d.md"}
	kept := []string{"a.md", "b.md", "sub/c.md", "sub/deep/d.md"}
	ignore := func(rel, content string) func(*testing.T, string) {
		return func(t *testing.T, root string) { writeRaw(t, content, root, rel) }
	}
	cases := map[string]struct {
		change func(t *testing.T, root string)
		args   []string
		want   []string
	}{
		"gitignore":        {change: ignore(".gitignore", "notes.md\n"), want: kept},
		"info exclude":     {change: ignore(".git/info/exclude", "notes.md\n"), want: kept},
		"nested gitignore": {change: ignore("sub/.gitignore", "deep/\n"), want: []string{"a.md", "b.md", "notes.md", "sub/c.md"}},
		"with max files":   {change: ignore(".gitignore", "notes.md\n"), args: []string{"--max-files", "1"}, want: kept},
		"with unreadable file and directory": {change: func(t *testing.T, root string) {
			writeRaw(t, "notes.md\n", root, ".gitignore")
			deny(t, root, "b.md")
			deny(t, root, "sub")
		}, want: kept},
		"unreadable nested gitignore": {change: func(t *testing.T, root string) {
			writeRaw(t, "notes.md\n", root, ".gitignore")
			writeRaw(t, "x\n", root, "sub/.gitignore")
			deny(t, root, "sub/.gitignore")
		}, want: all},
		"unreadable gitignore": {change: func(t *testing.T, root string) {
			writeRaw(t, "notes.md\n", root, ".gitignore")
			deny(t, root, ".gitignore")
		}, want: all},
		"broken repository": {change: func(t *testing.T, root string) {
			writeRaw(t, "notes.md\n", root, ".gitignore")
			writeRaw(t, "not a config [\n", root, ".git/config")
		}, want: all},
	}
	for name, tc := range cases {
		for mode, modeArgs := range pushModes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				s, root := newPushServer(t), t.TempDir()
				gitInit(t, root)
				writeTree(t, root, all...)
				s.push(t, root, "--docs")
				s.want(t, all...)
				tc.change(t, root)
				s.push(t, root, slices.Concat([]string{"--docs"}, modeArgs, tc.args)...)
				s.want(t, tc.want...)
			})
		}
	}
}

// Rules by directory name and file type exclude indexed files the same way.
func TestPushDropsFilesExcludedByName(t *testing.T) {
	t.Parallel()
	for mode, args := range pushModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, root := newPushServer(t), t.TempDir()
			writeTree(t, root, "a.md", "vendor/v.md", "sub/dist/d.md", "logo.png")
			s.index = map[string]string{"vendor/v.md": "h", "sub/dist/d.md": "h", "logo.png": "h"}
			s.push(t, root, args...)
			s.want(t, "a.md")
		})
	}
}

// Content never excludes a file: one that became binary or grew past the size
// cap is in the inventory, so it is not a deletion candidate.
func TestPushKeepsFilesNowBinaryOrLarge(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), t.TempDir()
	writeTree(t, root, "a.md", "bin.md", "big.md")
	s.push(t, root)
	writeRaw(t, "\x00\x01", root, "bin.md")
	writeRaw(t, strings.Repeat("x", pushMaxFileSize+10), root, "big.md")
	s.push(t, root)
	s.want(t, "a.md", "bin.md", "big.md")
}

// The subfolder's own rule says nothing about the parent's file of that name.
func TestPushSubfolderIgnoreKeepsParentNamesake(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), t.TempDir()
	gitInit(t, root)
	writeTree(t, root, "notes.md", "sub/c.md")
	s.push(t, root, "--docs")
	writeTree(t, root, "sub/notes.md")
	writeRaw(t, "notes.md\n", root, "sub/.gitignore")
	s.push(t, filepath.Join(root, "sub"), "--docs")
	s.want(t, "notes.md", "sub/c.md", "c.md")
}

// Pushing a subfolder under the whole project's name lists every path of the
// project as missing, because they are relative to the parent.
func TestPushSubfolderKeepsParentIndex(t *testing.T) {
	t.Parallel()
	for name, sub := range map[string]string{"indexed": "sub", "new": "fresh"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, root := newPushServer(t), t.TempDir()
			writeTree(t, root, "a.md", "gone.md", "sub/c.md")
			s.push(t, root)
			mustRemove(t, root, "gone.md")
			writeTree(t, root, sub+"/n.md")
			s.push(t, filepath.Join(root, sub), "--docs")
			for _, path := range []string{"a.md", "sub/c.md", "n.md"} {
				if got := s.paths(); !slices.Contains(got, path) {
					t.Errorf("indexed paths = %v, want %s", got, path)
				}
			}
			if slices.Contains(s.paths(), "gone.md") {
				t.Error("gone.md is on disk nowhere and should be deleted")
			}
		})
	}
}

// A file of the same name in a parent directory is not evidence that the
// project was indexed from there.
func TestPushDeletionIgnoresNamesakeInParent(t *testing.T) {
	t.Parallel()
	s, parent := newPushServer(t), t.TempDir()
	root := filepath.Join(parent, "docs")
	writeTree(t, parent, "README.md", "docs/README.md", "docs/a.md")
	s.push(t, root)
	mustRemove(t, root, "README.md")
	s.push(t, root)
	s.want(t, "a.md")
}

// Git-history documents and archive entries, found in projects the server
// indexed itself, are not paths a missing file can disprove.
func TestPushKeepsNonFileDocuments(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), t.TempDir()
	writeTree(t, root, "a.md", "lib.jar")
	s.index = map[string]string{"git:abc": "h", "lib.jar!A.class": "h", "old.jar!B.class": "h", "../up.md": "h"}
	s.push(t, root)
	s.want(t, "../up.md", "a.md", "git:abc", "lib.jar", "lib.jar!A.class")
}

func TestConfirmDeletedWhenTreeVanishes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	p := &pusher{tgt: indexTarget{indexPath: root}, projectFiles: []string{"a.md"}}
	if p.rootStillThere() {
		t.Error("no pushed file is on disk: absence proves nothing")
	}
	writeTree(t, root, "a.md")
	if !p.rootStillThere() {
		t.Error("a.md is on disk")
	}
}

// Hard links stand in for the two spellings a case-insensitive filesystem
// resolves to one file.
func TestCaseRenames(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTree(t, root, "readme.md", "other.md")
	if err := os.Link(filepath.Join(root, "readme.md"), filepath.Join(root, "README.md")); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	writeTree(t, root, "OTHER.md")
	p := &pusher{tgt: indexTarget{indexPath: root}}
	got := p.caseRenames([]string{"README.md", "OTHER.md", "x.md"}, map[string]string{"readme.md": "", "other.md": ""})
	if len(got) != 1 || !got["README.md"] {
		t.Errorf("caseRenames = %v, want only README.md", got)
	}
}

// Not parallel: it swaps os.Stderr.
func TestPushReportsWhatItKeeps(t *testing.T) {
	s, root := newPushServer(t), t.TempDir()
	gitInit(t, root)
	writeTree(t, root, "a.md", "b.md", "sub/c.md", "z.md")
	s.push(t, root)
	writeRaw(t, "x\n", root, ".gitignore")
	deny(t, root, ".gitignore")
	deny(t, root, "b.md")
	deny(t, root, "sub")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	func() {
		defer func() { os.Stderr = old; _ = w.Close() }()
		s.push(t, root, "--max-files", "2")
	}()
	out, _ := io.ReadAll(r)
	for _, want := range []string{
		"Could not list 1 directories; what is indexed under them is kept: sub",
		"Could not fully check git ignore rules; nothing leaves the index because of them: warning: unable to access",
		"Could not read 1 files; their indexed version is kept: b.md",
		"not part of this push: z.md",
		"absence could not be confirmed: sub/c.md",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("stderr lacks %q:\n%s", want, out)
		}
	}
}

func gitInit(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	cmd.Env = append(gitenv.Clean(os.Environ()), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("git init: %v\n%s", err, out)
	}
}
