package main

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/lgldsilva/semidx/pkg/client"
)

// pushServer reproduces the server's files/diff and files/batch contract:
// whatever is indexed and absent from the inventory is reported as deleted, and
// every requested deletion is obeyed.
type pushServer struct {
	mu    sync.Mutex
	index map[string]string // path -> hash
	posts []string          // paths whose content was uploaded, plus "project" per creation
	stuck string            // path whose deletion fails
	last  string            // counters of the last batch, as JSON fields
	v0510 bool              // reject empty files and report every deletion as done
	reqs  []batchRequest    // files/batch requests, in order
	*httptest.Server
}

// batchRequest is what one files/batch request asked for.
type batchRequest struct{ files, deletes []string }

func newPushServer(t *testing.T) *pushServer {
	t.Helper()
	s := &pushServer{index: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/projects", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.posts = append(s.posts, "project")
		_, _ = io.WriteString(w, `{"id":1,"name":"p"}`)
	})
	mux.HandleFunc("GET /api/v1/projects/p", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":1,"name":"p"}`)
	})
	mux.HandleFunc("POST /api/v1/projects/p/files/diff", s.diff)
	mux.HandleFunc("POST /api/v1/projects/p/files/batch", s.batch)
	mux.HandleFunc("GET /api/v1/projects/p/jobs/1", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, _ = io.WriteString(w, `{"id":1,"status":"succeeded",`+s.last+`}`)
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
	req := batchRequest{deletes: slices.Sorted(slices.Values(body.Delete))}
	for _, f := range body.Files {
		req.files = append(req.files, f.Path)
	}
	s.reqs = append(s.reqs, req)
	deleted, failed := 0, 0
	for _, path := range body.Delete {
		if path == s.stuck {
			failed++
			continue
		}
		delete(s.index, path)
		deleted++
	}
	indexed := 0
	for _, f := range body.Files {
		s.posts = append(s.posts, f.Path)
		if f.Path == s.stuck || s.v0510 && f.Content == "" {
			failed++
			continue
		}
		indexed++
		if strings.TrimSpace(f.Content) == "" {
			delete(s.index, f.Path)
			continue
		}
		s.index[f.Path] = indexing.ContentHash([]byte(f.Content))
	}
	s.last = fmt.Sprintf(`"indexed":%d,"files_indexed":%d,"deleted":%d,"deleted_files":%d,"errors":%d,"error_count":%d`,
		indexed, indexed, deleted, deleted, failed, failed)
	if r.URL.Query().Get("sync") != "true" {
		w.WriteHeader(http.StatusAccepted)
	}
	_, _ = io.WriteString(w, `{"job_id":1,"status":"queued",`+s.last+`}`)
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
	if err := s.tryPush(root, args...); err != nil {
		t.Fatalf("push %v: %v", args, err)
	}
}

func (s *pushServer) tryPush(root string, args ...string) error {
	d := &deps{
		cfg:       &config.Config{},
		client:    &clientconfig.Config{ServerURL: s.URL, Token: "tok"},
		emb:       &constEmbedder{fakeDimsEmbedder{dims: 3}},
		useRemote: true,
	}
	c := newPushCmd(d)
	c.SetContext(context.Background())
	c.SetArgs(append([]string{"--project", root, "--name", "p"}, args...))
	c.SilenceUsage, c.SilenceErrors = true, true
	return c.Execute()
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
// the index although it is still on disk (it may be a secret), but the
// other files must survive whatever hides them.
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

// TestPushStopsWhenIgnoreRulesFail is a regression test: when git could not
// apply the ignore rules, the files they hide were uploaded.
func TestPushStopsWhenIgnoreRulesFail(t *testing.T) {
	t.Parallel()
	for name, breakRules := range map[string]func(t *testing.T, root string){
		"unreadable gitignore": func(t *testing.T, root string) { deny(t, root, ".gitignore") },
		"unreadable nested gitignore": func(t *testing.T, root string) {
			writeRaw(t, "x\n", root, "sub/.gitignore")
			deny(t, root, "sub/.gitignore")
		},
		"broken config": func(t *testing.T, root string) { writeRaw(t, "broken [\n", root, ".git/config") },
		"missing HEAD":  func(t *testing.T, root string) { mustRemove(t, root, ".git", "HEAD") },
	} {
		for mode, args := range pushModes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				s, root := newPushServer(t), t.TempDir()
				gitInit(t, root)
				writeTree(t, root, "a.md", "notes.md", "sub/c.md")
				s.push(t, root, "--docs")
				uploaded := len(s.posts)
				writeRaw(t, "credentials.json\nnotes.md\n", root, ".gitignore")
				writeTree(t, root, "a2.md", "credentials.json")
				breakRules(t, root)
				if err := s.tryPush(root, append([]string{"--docs"}, args...)...); err == nil {
					t.Error("push succeeded without the ignore rules")
				}
				if len(s.posts) != uploaded {
					t.Errorf("sent %v, want nothing", s.posts[uploaded:])
				}
				s.want(t, "a.md", "notes.md", "sub/c.md")
			})
		}
	}
}

// Git refuses to judge a submodule's files from the outer repository; that must
// neither stop the push nor drop the rules of either one.
func TestPushAppliesIgnoreRulesAcrossSubmodules(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), t.TempDir()
	lib := filepath.Join(t.TempDir(), "lib")
	writeTree(t, lib, "x.md")
	writeRaw(t, "inner.md\n", lib, ".gitignore")
	gitInit(t, lib)
	gitRun(t, lib, "add", ".")
	gitRun(t, lib, "commit", "-qm", "init")
	gitInit(t, root)
	gitRun(t, root, "submodule", "add", "-q", lib, "deps/lib")
	writeTree(t, root, "a.md", "outer.md", "deps/lib/inner.md", "deps/lib/deep/y.md", "scratch/credentials.json", "loose/z.md")
	for _, clone := range []string{"scratch", "loose"} { // not submodules: the outer rules apply
		gitInit(t, filepath.Join(root, clone))
	}
	writeTree(t, root, "loose/outer.md", "loose/credentials.json", "loose/.git/info/exclude")
	writeRaw(t, "credentials.json\n", root, "loose/.git/info/exclude")
	writeRaw(t, "outer.md\nscratch/\n", root, ".gitignore")
	s.push(t, root)
	s.want(t, "a.md", "deps/lib/x.md", "deps/lib/deep/y.md", "loose/z.md")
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
			s.push(t, filepath.Join(root, sub), "--docs") // identical: nothing stale any more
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

// TestPushRootDeletesDespiteNamesakes is a regression test: app/config.json
// under a project itself called app looked like the root's config.json seen from
// the parent, so it never left the index.
func TestPushRootDeletesDespiteNamesakes(t *testing.T) {
	t.Parallel()
	for name, git := range map[string]bool{"git": true, "plain folder": false} {
		for mode, args := range pushModes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				s, root := newPushServer(t), filepath.Join(t.TempDir(), "app")
				writeTree(t, root, "config.json", "app/config.json", "app/ignored.json", "ignored.json", "a.md")
				if git {
					gitInit(t, root)
				}
				s.push(t, root)
				mustRemove(t, root, "app", "config.json")
				want := []string{"a.md", "config.json", "ignored.json"}
				if git {
					writeRaw(t, "app/ignored.json\n", root, ".gitignore")
				} else {
					mustRemove(t, root, "app", "ignored.json")
				}
				s.push(t, root, args...)
				s.want(t, want...)
			})
		}
	}
}

// At the root of a repository a parent's file of the same name means nothing.
// In a plain folder the index could be relative to that parent: keep the entry.
func TestPushNamesakeInParent(t *testing.T) {
	t.Parallel()
	for name, git := range map[string]bool{"git": true, "plain folder": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, parent := newPushServer(t), t.TempDir()
			root := filepath.Join(parent, "docs")
			writeTree(t, parent, "README.md", "docs/README.md", "docs/a.md")
			want := []string{"a.md", "README.md"}
			if git {
				gitInit(t, root)
				want = want[:1]
			}
			s.push(t, root)
			mustRemove(t, root, "README.md")
			s.push(t, root)
			s.want(t, want...)
		})
	}
}

// TestPushSubfolderKeepsUncheckableParentFiles is a regression test: a path that
// could not be checked under the parent was deleted.
func TestPushSubfolderKeepsUncheckableParentFiles(t *testing.T) {
	t.Parallel()
	for mode, args := range pushModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, root := newPushServer(t), t.TempDir()
			writeTree(t, root, "private/a.md", "docs/b.md")
			s.push(t, root)
			deny(t, root, "private")
			s.push(t, filepath.Join(root, "docs"), append([]string{"--docs"}, args...)...)
			if got := s.paths(); !slices.Contains(got, "private/a.md") {
				t.Errorf("indexed paths = %v, want private/a.md kept", got)
			}
		})
	}
}

// TestPushSubfolderKeepsVersionItCannotReplace is a regression test: a file that
// became binary has a hash but no content to send, so deleting its old path
// removed the only searchable version.
func TestPushSubfolderKeepsVersionItCannotReplace(t *testing.T) {
	t.Parallel()
	for mode, args := range pushModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, root := newPushServer(t), t.TempDir()
			writeTree(t, root, "sub/a.txt")
			s.push(t, root)
			writeRaw(t, "a\x00b\x00", root, "sub/a.txt")
			s.push(t, filepath.Join(root, "sub"), append([]string{"--docs"}, args...)...)
			s.want(t, "sub/a.txt")
		})
	}
}

// The server refuses sensitive files embedded by the client, so they do not
// replace the version under the old path either.
func TestPushEmbeddedKeepsSensitiveVersion(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), t.TempDir()
	writeTree(t, root, "sub/credentials.json")
	s.push(t, root)
	s.stuck = "credentials.json"
	s.push(t, filepath.Join(root, "sub"), "--docs", "--embed-locally")
	s.want(t, "sub/credentials.json")
}

// TestPushSubfolderDropsIgnoredFile is a regression test: a file proven ignored
// stayed searchable because the rest of the index points to the parent.
func TestPushSubfolderDropsIgnoredFile(t *testing.T) {
	t.Parallel()
	for mode, args := range pushModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, root := newPushServer(t), t.TempDir()
			gitInit(t, root)
			writeTree(t, root, "a.md", "sub/b.md", "sub/secret.json")
			s.push(t, root)
			writeRaw(t, "secret.json\n", root, "sub/.gitignore")
			for range 2 {
				s.push(t, filepath.Join(root, "sub"), append([]string{"--docs"}, args...)...)
				s.want(t, "a.md", "b.md", "sub/b.md")
			}
		})
	}
}

// TestPushEmptyFilesOnOldServer is a regression test: server v0.51.0 rejects
// files without content, so a project with an empty file that was never indexed
// failed on every push.
func TestPushEmptyFilesOnOldServer(t *testing.T) {
	t.Parallel()
	for mode, args := range pushModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, root := newPushServer(t), t.TempDir()
			s.v0510 = true
			writeTree(t, root, "a.py", "b.py")
			writeRaw(t, "", root, "__init__.py")
			for range 2 {
				s.push(t, root, args...)
				s.want(t, "a.py", "b.py")
			}
			writeRaw(t, "", root, "b.py")
			s.push(t, root, args...)
			s.want(t, "a.py")
		})
	}
}

// TestPushFailsWhenServerCannotEmpty is a regression test: an emptied file is
// removed by push, and a failure there ended as a success. An
// indexing error in the same push is still not a failed removal.
func TestPushFailsWhenServerCannotEmpty(t *testing.T) {
	t.Parallel()
	for mode, args := range pushModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, root := newPushServer(t), t.TempDir()
			writeTree(t, root, "a.md", "secret.md", "empty.md")
			s.push(t, root)
			writeTree(t, root, "b.md", "c.md")
			writeRaw(t, "", root, "secret.md")
			writeRaw(t, "\n", root, "empty.md")
			s.reqs = nil
			s.stuck = "b.md"
			if err := s.tryPush(root, args...); err != nil {
				t.Errorf("push = %v, want an indexing error only reported", err)
			}
			for i, req := range s.reqs {
				if first := i == 0; first != slices.Equal(req.deletes, []string{"empty.md", "secret.md"}) || first != (len(req.files) == 0) {
					t.Errorf("requests = %v, want the emptied files deleted by the first one alone", s.reqs)
				}
			}
			if len(s.reqs) < 2 {
				t.Errorf("requests = %v, want the other files sent too", s.reqs)
			}
			s.want(t, "a.md", "c.md")
			s.index["secret.md"], s.stuck = "h", "secret.md"
			writeTree(t, root, "late.md")
			if err := s.tryPush(root, args...); err == nil || !strings.Contains(err.Error(), "delete 1 of 2") {
				t.Errorf("push = %v, want the failed removal reported", err)
			}
			s.want(t, "a.md", "b.md", "c.md", "late.md", "secret.md") // the rest still goes
		})
	}
}

// A path that leads back into the pushed folder is only dropped when this push
// covers the file it leads to.
func TestPushSubfolderKeepsFilesItDidNotCover(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), t.TempDir()
	writeTree(t, root, "sub/a.md", "sub/b.md")
	s.push(t, root)
	s.push(t, filepath.Join(root, "sub"), "--max-files", "1")
	s.want(t, "a.md", "sub/b.md")
}

// TestPushReconcilesFolderLeftEmpty is a regression test: with no indexable file
// left, push stopped before asking the server and the last file stayed indexed.
func TestPushReconcilesFolderLeftEmpty(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, root string){
		"removed": func(t *testing.T, root string) { mustRemove(t, root, "a.md") },
		"ignored": func(t *testing.T, root string) { writeRaw(t, "a.md\n", root, ".gitignore") },
	} {
		for mode, args := range pushModes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				s, root := newPushServer(t), t.TempDir()
				gitInit(t, root)
				writeTree(t, root, "a.md")
				s.push(t, root)
				change(t, root)
				s.push(t, root, args...)
				s.want(t)
			})
		}
	}
}

// An empty or missing folder may be a volume that is not mounted.
func TestPushEmptyRootDeletesNothing(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), filepath.Join(t.TempDir(), "vol")
	writeTree(t, root, "a.md")
	s.push(t, root)
	mustRemove(t, root, "a.md")
	s.push(t, root)
	s.want(t, "a.md")
	mustRemove(t, root)
	s.push(t, root)
	s.want(t, "a.md")
}

// TestPushFailsWhenServerCannotDelete is a regression test: a deletion the
// server reported as failed ended as a success.
func TestPushFailsWhenServerCannotDelete(t *testing.T) {
	t.Parallel()
	for mode, args := range pushModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, root := newPushServer(t), t.TempDir()
			writeTree(t, root, "a.md", "gone.md", "stuck.md")
			s.push(t, root)
			mustRemove(t, root, "gone.md")
			mustRemove(t, root, "stuck.md")
			writeTree(t, root, "b.md", "c.md")
			s.stuck = "stuck.md"
			s.index["blank.md"] = "h" // emptied: its removal goes ahead
			writeRaw(t, "", root, "blank.md")
			err := s.tryPush(root, args...)
			if err == nil || !strings.Contains(err.Error(), "delete 1 of 2") {
				t.Errorf("push = %v, want the failed deletion reported", err)
			}
			s.want(t, "a.md", "b.md", "c.md", "stuck.md")
		})
	}
}

// Two hard links whose names differ only in case are two files.
func TestPushKeepsHardLinksDifferingInCase(t *testing.T) {
	t.Parallel()
	s, root := newPushServer(t), t.TempDir()
	writeTree(t, root, "README.md")
	if err := os.Link(filepath.Join(root, "README.md"), filepath.Join(root, "readme.md")); err != nil {
		t.Skipf("needs hard links on a case-sensitive filesystem: %v", err)
	}
	s.push(t, root)
	s.push(t, root, "--max-files", "1")
	s.want(t, "README.md", "readme.md")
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
	diff := &client.DiffResponse{Deleted: []string{"gone.md"}}
	contents := map[string]string{"a.md": "text"}
	if got := p.confirmDeleted(context.Background(), diff, contents); len(got) != 0 {
		t.Errorf("no pushed file is on disk any more, yet %v would be deleted", got)
	}
	writeTree(t, root, "a.md")
	if got := p.confirmDeleted(context.Background(), diff, contents); !slices.Equal(got, diff.Deleted) {
		t.Errorf("confirmDeleted = %v, want %v", got, diff.Deleted)
	}
}

// Not parallel: it swaps os.Stderr.
func TestPushReportsWhatItKeeps(t *testing.T) {
	s, root := newPushServer(t), t.TempDir()
	gitInit(t, root)
	writeTree(t, root, "a.md", "b.md", "sub/c.md", "z.md")
	s.push(t, root)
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
	gitRun(t, dir, "init", "-q")
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(gitenv.Clean(os.Environ()), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
