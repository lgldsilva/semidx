package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"github.com/lgldsilva/semidx/internal/clientconfig"
	"github.com/lgldsilva/semidx/internal/config"
)

// indexedFn is the only chunk the fake server knows: six lines that were at
// the top of internal/service.go when the project was indexed.
const indexedFn = "func Verify(t string) error {\n\tif t == \"\" {\n\t\treturn errors.New(\"empty token\")\n\t}\n\treturn nil\n}"

// localLinesServer is a semidx server holding one project, github.com/acme/app,
// and answering one search. It records every request so a test can prove that
// relocating hits talks to the server no further and sends nothing local.
type localLinesServer struct {
	mu       sync.Mutex
	requests []string
	bodies   []string
	*httptest.Server
}

func newLocalLinesServer(t *testing.T, extra ...string) *localLinesServer {
	t.Helper()
	s := &localLinesServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/projects", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"projects":[{"name":"app","model":"bge-m3","status":"indexed",`+
			`"path":"/server/index","source_type":"git","git_url":"https://github.com/acme/app.git","identity":"app"}`+strings.Join(extra, "")+`]}`)
	})
	mux.HandleFunc("POST /api/v1/projects/app/search", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"project": "app", "model": "bge-m3", "route": "vector",
			"results": []map[string]any{{
				"path": "internal/service.go", "start_line": 1, "end_line": 6, "score": 0.9, "content": indexedFn, "stale": true,
			}},
		})
	})
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, r.Method+" "+r.URL.Path)
		s.bodies = append(s.bodies, string(body))
		s.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *localLinesServer) recorded() (requests, bodies []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...), append([]string(nil), s.bodies...)
}

// checkoutOfApp creates a clone of github.com/acme/app with fn at line 31 of
// internal/service.go (30 lines were inserted above it after indexing) and
// makes it the current directory. It returns the worktree root.
func checkoutOfApp(t *testing.T, fn string) string {
	t.Helper()
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q")
	gitRun(t, repo, "remote", "add", "origin", "git@github.com:acme/app.git")
	if err := os.MkdirAll(filepath.Join(repo, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRaw(t, strings.Repeat("// inserted line\n", 30)+fn+"\n", repo, "internal/service.go")
	t.Chdir(repo)
	return repo
}

// captureCLI runs one cobra command with stdout and stderr captured.
func captureCLI(t *testing.T, run func() error) (stdout, stderr string, err error) {
	t.Helper()
	capture := func(stream **os.File) func() string {
		old := *stream
		f, err := os.CreateTemp(t.TempDir(), "output")
		if err != nil {
			t.Fatal(err)
		}
		*stream = f
		t.Cleanup(func() { *stream = old; _ = f.Close() })
		return func() string {
			*stream = old
			data, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
	}
	out, errs := capture(&os.Stdout), capture(&os.Stderr)
	err = run()
	return out(), errs(), err
}

func remoteDeps(s *localLinesServer) *deps {
	return &deps{
		cfg:       &config.Config{},
		client:    &clientconfig.Config{ServerURL: s.URL, Token: "tok"},
		useRemote: true,
	}
}

// execute runs one cobra command in-process, as the push tests do.
func execute(cmd *cobra.Command, args ...string) error {
	cmd.SetArgs(args)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	return cmd.Execute()
}

func TestSearchLocalLinesConfirmsShiftedLines(t *testing.T) {
	s := newLocalLinesServer(t)
	checkoutOfApp(t, indexedFn)
	args := []string{"--query", "fallback", "--local-lines"}
	stdout, _, err := captureCLI(t, func() error { return execute(newSearchCmd(remoteDeps(s)), args...) })
	if err != nil {
		t.Fatalf("search %v: %v\n%s", args, err, stdout)
	}
	for _, want := range []string{
		"File: internal/service.go:1-6\n", // the indexed address is kept
		"Local: internal/service.go:31-36 — location confirmed in the current checkout\n",
		"  31│ func Verify(t string) error {\n", // the preview is numbered from the local line
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, stdout)
		}
	}
	requests, bodies := s.recorded()
	if want := []string{"GET /api/v1/projects", "POST /api/v1/projects/app/search"}; strings.Join(requests, "|") != strings.Join(want, "|") {
		t.Errorf("requests = %v, want %v", requests, want)
	}
	if strings.Contains(strings.Join(bodies, "\n"), "inserted line") {
		t.Errorf("local file content reached the server:\n%s", strings.Join(bodies, "\n"))
	}
}

func TestSearchWithoutLocalLinesIsUnchanged(t *testing.T) {
	s := newLocalLinesServer(t)
	checkoutOfApp(t, indexedFn)
	for _, args := range [][]string{
		{"--query", "fallback"},
		{"--query", "fallback", "--json"},
	} {
		stdout, _, err := captureCLI(t, func() error { return execute(newSearchCmd(remoteDeps(s)), args...) })
		if err != nil {
			t.Fatalf("search %v: %v\n%s", args, err, stdout)
		}
		if strings.Contains(stdout, "Local") || strings.Contains(stdout, "local_") {
			t.Errorf("search %v must not mention local lines without the flag:\n%s", args, stdout)
		}
		if !strings.Contains(stdout, "internal/service.go:1") && !strings.Contains(stdout, `"start_line": 1`) {
			t.Errorf("search %v lost the indexed address:\n%s", args, stdout)
		}
	}
}

func TestSgrepLocalLines(t *testing.T) {
	s := newLocalLinesServer(t)
	repo := checkoutOfApp(t, indexedFn)
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	stdout, _, err := captureCLI(t, func() error {
		return execute(newSgrepCmd(remoteDeps(s)), "--query", "fallback", "--local-lines")
	})
	if err != nil {
		t.Fatalf("sgrep: %v\n%s", err, stdout)
	}
	if want := real + "/internal/service.go:31:func Verify(t string) error {\n"; stdout != want {
		t.Errorf("sgrep --local-lines = %q, want %q", stdout, want)
	}

	stdout, _, err = captureCLI(t, func() error {
		return execute(newSgrepCmd(remoteDeps(s)), "--query", "fallback")
	})
	if err != nil {
		t.Fatalf("sgrep: %v\n%s", err, stdout)
	}
	if want := "/server/index/internal/service.go:1:func Verify(t string) error {\n"; stdout != want {
		t.Errorf("sgrep = %q, want %q", stdout, want)
	}
}

func TestLocalLinesJSONKeepsBothAddresses(t *testing.T) {
	s := newLocalLinesServer(t)
	checkoutOfApp(t, indexedFn)
	for _, cmd := range []*cobra.Command{newSearchCmd(remoteDeps(s)), newSgrepCmd(remoteDeps(s))} {
		stdout, _, err := captureCLI(t, func() error {
			return execute(cmd, "--query", "fallback", "--local-lines", "--json")
		})
		if err != nil || !json.Valid([]byte(stdout)) {
			t.Fatalf("%s: %v\n%s", cmd.Name(), err, stdout)
		}
		for _, want := range []string{`"start_line": 1`, `"end_line": 6`, `"stale": true`, `"local_lines": "confirmed"`, `"local_start_line": 31`, `"local_end_line": 36`} {
			if !strings.Contains(stdout, want) {
				t.Errorf("%s --json lacks %s:\n%s", cmd.Name(), want, stdout)
			}
		}
	}
}

func TestSearchLocalLinesReportsEditedContent(t *testing.T) {
	s := newLocalLinesServer(t)
	checkoutOfApp(t, strings.Replace(indexedFn, "empty token", "blank token", 1))
	stdout, _, err := captureCLI(t, func() error {
		return execute(newSearchCmd(remoteDeps(s)), "--query", "fallback", "--local-lines")
	})
	if err != nil || !strings.Contains(stdout, "Local: location not confirmed (the indexed lines are not in the local file)") {
		t.Fatalf("edited block: %v, %q", err, stdout)
	}
}

func TestSearchLocalLinesOutsideACheckoutOfTheProject(t *testing.T) {
	s := newLocalLinesServer(t)
	t.Chdir(t.TempDir()) // not a git checkout at all
	stdout, _, err := captureCLI(t, func() error {
		return execute(newSearchCmd(remoteDeps(s)), "--project", "app", "--query", "fallback", "--local-lines")
	})
	if err != nil {
		t.Fatalf("search: %v\n%s", err, stdout)
	}
	if want := "Local: location not confirmed (the current directory is not a git checkout)\n"; !strings.Contains(stdout, want) {
		t.Errorf("output lacks %q:\n%s", want, stdout)
	}
	if strings.Contains(stdout, "confirmed in the current checkout") {
		t.Errorf("nothing may be confirmed outside the repository:\n%s", stdout)
	}
}

func TestSearchLocalLinesRequiresRemote(t *testing.T) {
	d := &deps{cfg: &config.Config{}, localIndexPath: filepath.Join(t.TempDir(), "index.db")}
	err := execute(newSearchCmd(d), "--query", "fallback", "--local-lines")
	if err == nil || !strings.Contains(err.Error(), "requires remote search") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSgrepLocalLinesFromSubdir(t *testing.T) {
	s := newLocalLinesServer(t)
	repo := checkoutOfApp(t, indexedFn)
	t.Chdir(filepath.Join(repo, "internal"))
	stdout, _, err := captureCLI(t, func() error {
		return execute(newSgrepCmd(remoteDeps(s)), "--query", "fallback", "--project", "app", "--local-lines")
	})
	real, _ := filepath.EvalSymlinks(repo)
	if err != nil || !strings.HasPrefix(stdout, filepath.Join(real, "internal/service.go")+":31:") {
		t.Fatalf("sgrep: %v, %q", err, stdout)
	}
}

func TestSgrepLocalLinesUnconfirmed(t *testing.T) {
	s := newLocalLinesServer(t)
	checkoutOfApp(t, indexedFn+"\n"+indexedFn)
	stdout, stderr, err := captureCLI(t, func() error {
		return execute(newSgrepCmd(remoteDeps(s)), "--query", "fallback", "--local-lines")
	})
	if err != nil || stdout != "" || !strings.Contains(stderr, "location not confirmed") {
		t.Fatalf("sgrep: %v, out %q err %q", err, stdout, stderr)
	}
}

func TestLocalLinesDuplicateRemoteName(t *testing.T) {
	s := newLocalLinesServer(t, `,{"name":"app","identity":"other","git_url":"https://github.com/other/app.git"}`)
	checkoutOfApp(t, indexedFn)
	out, _, err := captureCLI(t, func() error {
		return execute(newSearchCmd(remoteDeps(s)), "--query", "fallback", "--local-lines", "--json")
	})
	if err != nil || !strings.Contains(out, `"local_lines": "unavailable"`) || strings.Contains(out, "local_start_line") {
		t.Fatalf("homonymous projects: %v, %q", err, out)
	}
}
