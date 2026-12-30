package searchtargets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/lgldsilva/semidx/internal/gitmeta"
	"github.com/lgldsilva/semidx/internal/search"
	"github.com/lgldsilva/semidx/internal/store"
	"github.com/lgldsilva/semidx/pkg/client"
)

// fn is a six-line chunk without the optional AST label.
const fn = "func Verify(t string) error {\n\tif t == \"\" {\n\t\treturn errors.New(\"empty token\")\n\t}\n\treturn nil\n}"

const fnLast = 5 // strings.Count(fn, "\n")

const fnLabel = "[func] Verify\n" + fn // an AST symbol chunk: label + file lines

// filler returns n distinct comment lines, each terminated by "\n".
func filler(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "// filler line %d\n", i)
	}
	return b.String()
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLocateInFile(t *testing.T) {
	cases := []struct {
		name       string
		content    string // indexed chunk content
		file       string // current checkout file
		wantStatus store.LocalLinesStatus
		wantStart  int
		wantEnd    int
	}{
		{"30 lines inserted above", fn, filler(30) + fn + "\n" + filler(3), store.LocalLinesConfirmed, 31, 31 + fnLast},
		{"lines removed above", fn, fn + "\n" + filler(30), store.LocalLinesConfirmed, 1, 1 + fnLast},
		{"line edited inside the block", fn, filler(30) + strings.Replace(fn, "empty token", "blank token", 1), store.LocalLinesNotFound, 0, 0},
		{"block deleted", fn, filler(30), store.LocalLinesNotFound, 0, 0},
		{"block appears twice", fn, fn + "\n" + filler(5) + "\n" + fn + "\n", store.LocalLinesAmbiguous, 0, 0},
		{"single line, unique", "package main", filler(2) + "package main\n", store.LocalLinesConfirmed, 3, 3},
		{"single line, repeated", "}", "a\n}\nb\n}\n", store.LocalLinesAmbiguous, 0, 0},
		{"CRLF file, LF chunk", fn, strings.ReplaceAll(fn, "\n", "\r\n") + "\r\n", store.LocalLinesConfirmed, 1, 1 + fnLast},
		{"LF file, CRLF chunk", strings.ReplaceAll(fn, "\n", "\r\n"), fn + "\n", store.LocalLinesConfirmed, 1, 1 + fnLast},
		{"block re-indented", fn, strings.ReplaceAll(fn, "\t", "    ") + "\n", store.LocalLinesNotFound, 0, 0},
		{"first line trimmed like the chunker trims", "func Verify(t string) error {", "\tfunc Verify(t string) error {\n", store.LocalLinesConfirmed, 1, 1},
		{"prose chunk with a blank line", "# Title\n\nbody text", filler(4) + "# Title\n\nbody text\n", store.LocalLinesConfirmed, 5, 7},
		{"file without trailing newline", fn, filler(1) + fn, store.LocalLinesConfirmed, 2, 2 + fnLast},
		{"overlapping copies", "a\na", "a\na\na", store.LocalLinesAmbiguous, 0, 0},
		{"no partial lines", "a", "ab\nba\n", store.LocalLinesNotFound, 0, 0},
		{"line terminator", "a\r\n", "a", store.LocalLinesConfirmed, 1, 1},
		{"empty file", fn, "", store.LocalLinesNotFound, 0, 0},
		{"block longer than the file", fn, "package main", store.LocalLinesNotFound, 0, 0},
		{"AST label is not a file line", fnLabel, filler(3) + fn + "\n", store.LocalLinesConfirmed, 4, 4 + fnLast},
		{"AST label also quoted literally elsewhere", fnLabel, fnLabel + "\n" + fn + "\n", store.LocalLinesAmbiguous, 0, 0},
		{"label alone has no source lines", "[func] Verify", fn, store.LocalLinesUnavailable, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			height := strings.Count(strings.TrimSuffix(c.content, "\n"), "\n") + 1
			if c.content == fnLabel {
				height--
			}
			got := locateInFile(&store.SearchResult{Content: c.content, StartLine: 1, EndLine: height}, boundedLines(c.file))
			if got.Status != c.wantStatus || got.StartLine != c.wantStart || got.EndLine != c.wantEnd {
				t.Fatalf("locateInFile = %+v, want %s %d-%d", got, c.wantStatus, c.wantStart, c.wantEnd)
			}
			if c.wantStatus == store.LocalLinesConfirmed && got.Reason != "" {
				t.Errorf("a confirmed hit carries no reason, got %q", got.Reason)
			}
			if c.wantStatus != store.LocalLinesConfirmed && got.Reason == "" {
				t.Errorf("a non-confirmed hit must say why it is not confirmed")
			}
		})
	}
}

func TestLocateShiftedLinesProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 100).Draw(t, "shift")
		count := rapid.IntRange(1, 10).Draw(t, "copies")
		sep := rapid.SampledFrom([]string{"\n", "\r\n"}).Draw(t, "eol")
		file := strings.ReplaceAll(filler(n)+strings.Repeat(fn+"\n", count), "\n", sep)
		hit := &store.SearchResult{Content: fn, StartLine: 1, EndLine: 6}
		got := locateInFile(hit, boundedLines(file))
		if count == 1 && (got.Status != store.LocalLinesConfirmed || got.StartLine != n+1 || got.EndLine != n+6) {
			t.Fatalf("wrong location after %d lines: %+v", n, got)
		}
		if count > 1 && (got.Status != store.LocalLinesAmbiguous || got.StartLine != 0 || got.EndLine != 0) {
			t.Fatalf("repeated block: %+v", got)
		}
	})
}

// stubCwd makes osGetwd report dir for the duration of the test.
func stubCwd(t *testing.T, dir string) {
	t.Helper()
	old := osGetwd
	osGetwd = func() (string, error) { return dir, nil }
	t.Cleanup(func() { osGetwd = old })
}

// checkoutFixture is a git checkout of github.com/acme/app with fn at line 31
// of internal/service.go, made the current directory for the test.
func checkoutFixture(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	gitInit(t, repo, []string{"remote", "add", "origin", "git@github.com:acme/app.git"})
	writeFile(t, filepath.Join(repo, "internal", "service.go"), filler(30)+fn+"\n")
	stubCwd(t, filepath.Join(repo, "internal")) // a subdirectory: the root is the worktree toplevel
	return repo
}

// sampleHits is a response with a real hit, a hit on a missing file and a
// graph placeholder without content.
func sampleHits() *search.Response {
	return &search.Response{Results: []store.SearchResult{
		{FilePath: "internal/service.go", Content: fn, StartLine: 1, EndLine: 6},
		{FilePath: "internal/gone.go", Content: fn, StartLine: 1, EndLine: 6},
		{FilePath: "internal/service.go", Source: "graph"},
	}}
}

func TestLocateResultsConfirmsTheSameRepository(t *testing.T) {
	ctx := context.Background()
	repo := checkoutFixture(t)
	cases := map[string]*store.Project{
		"server project registered over https": {Name: "app", SourceType: "git", GitURL: "https://github.com/acme/app.git", Identity: "app"},
		"pushed project carrying the origin":   {Name: "app", SourceType: "push", GitURL: "git@github.com:acme/app.git", Identity: "app"},
		"project keyed by the git identity":    {Name: "app", GitURL: "https://github.com/acme/app", Identity: gitmeta.Resolve(ctx, repo).Identity},
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			resp := sampleHits()
			LocateResults(ctx, resp, p)
			first := resp.Results[0]
			if got := first.LocalLines; got == nil || got.Status != store.LocalLinesConfirmed || got.StartLine != 31 || got.EndLine != 31+fnLast || got.Reason != "" {
				t.Errorf("first hit = %+v, want confirmed at 31-%d", got, 31+fnLast)
			}
			if first.StartLine != 1 || first.EndLine != 6 {
				t.Errorf("the indexed lines must be preserved, got %d-%d", first.StartLine, first.EndLine)
			}
			if got := resp.Results[1].LocalLines; got == nil || got.Status != store.LocalLinesUnavailable || !strings.Contains(got.Reason, "file not found") {
				t.Errorf("missing file hit = %+v, want unavailable (file not found)", got)
			}
			if got := resp.Results[2].LocalLines; got == nil || got.Status != store.LocalLinesUnavailable || got.Reason != "no indexed lines to locate" {
				t.Errorf("graph placeholder = %+v, want unavailable (no indexed lines to locate)", got)
			}
		})
	}
}

func TestLocateResultsRefusesOtherCheckouts(t *testing.T) {
	ctx := context.Background()
	checkoutFixture(t)
	cases := map[string]struct {
		project *store.Project
		reason  string
	}{
		"same name, another repository": {&store.Project{Name: "app", SourceType: "git", GitURL: "https://github.com/acme/other.git", Identity: "app"}, `the current checkout is not the repository of project "app"`},
		"no origin on record":           {&store.Project{Name: "app", Identity: "app"}, `the current checkout is not the repository of project "app"`},
		"no project":                    {nil, "the hit has no project to check the checkout against"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			resp := sampleHits()
			LocateResults(ctx, resp, c.project)
			for i, r := range resp.Results {
				got := r.LocalLines
				if got == nil || got.Status != store.LocalLinesUnavailable || got.Reason != c.reason {
					t.Errorf("hit %d = %+v, want unavailable with reason %q", i, got, c.reason)
				}
			}
		})
	}
}

func TestLocateResultsOutsideGitOrWithoutCwd(t *testing.T) {
	ctx := context.Background()
	plain := t.TempDir()
	writeFile(t, filepath.Join(plain, "service.go"), fn+"\n")
	resp := &search.Response{Results: []store.SearchResult{{FilePath: "service.go", Content: fn, StartLine: 1, EndLine: 6}}}
	stubCwd(t, plain)
	LocateResults(ctx, resp, &store.Project{Name: "app", GitURL: "https://github.com/acme/app.git"})
	if got := resp.Results[0].LocalLines; got == nil || got.Reason != "the current directory is not a git checkout" {
		t.Errorf("plain directory: got %+v", got)
	}

	osGetwd = func() (string, error) { return "", errors.New("no cwd") }
	resp = &search.Response{Results: []store.SearchResult{{FilePath: "service.go", Content: fn, StartLine: 1, EndLine: 6}}}
	LocateResults(ctx, resp, &store.Project{Name: "app"})
	if got := resp.Results[0].LocalLines; got == nil || got.Reason != "the current directory could not be determined" {
		t.Errorf("no cwd: got %+v", got)
	}
	LocateResults(ctx, nil, nil) // must not panic
}

// TestHomonymousProjectsAreNotConfused: two projects named "app" from
// different repositories. A bare --project "app" is refused as ambiguous
// before any search, and when a project is passed explicitly the relocation
// still confirms only the one whose repository is checked out here.
func TestHomonymousProjectsAreNotConfused(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitInit(t, repo, []string{"remote", "add", "origin", "https://github.com/acme/app.git"})
	writeFile(t, filepath.Join(repo, "service.go"), fn+"\n")
	stubCwd(t, repo)
	this := &store.Project{Name: "app", SourceType: "git", GitURL: "git@github.com:acme/app.git", Identity: "app"}
	other := &store.Project{Name: "app", SourceType: "git", GitURL: "https://gitlab.com/someone/app.git", Identity: "other"}
	lister := &fakeLister{projects: []client.Project{
		{Name: other.Name, SourceType: other.SourceType, GitURL: other.GitURL, Identity: other.Identity},
		{Name: this.Name, SourceType: this.SourceType, GitURL: this.GitURL, Identity: this.Identity},
	}}
	if _, err := ResolveRemoteProject(ctx, lister, "app"); err == nil || !strings.Contains(err.Error(), "ambiguous project name") {
		t.Fatalf("a bare name shared by two projects must be refused, got err %v", err)
	}

	located := func(p *store.Project) *store.LocalLines {
		resp := &search.Response{Results: []store.SearchResult{{FilePath: "service.go", Content: fn, StartLine: 1, EndLine: 6}}}
		LocateResults(ctx, resp, p)
		return resp.Results[0].LocalLines
	}
	if got := located(other); got.Status != store.LocalLinesUnavailable || !strings.Contains(got.Reason, "not the repository") {
		t.Errorf("the other project's hit must not be located here, got %+v", got)
	}
	if got := located(this); got.Status != store.LocalLinesConfirmed || got.StartLine != 1 {
		t.Errorf("this repository's project should confirm at line 1, got %+v", got)
	}
}

func TestRejectUnsafeLocalMatches(t *testing.T) {
	root := checkoutFixture(t)
	writeFile(t, filepath.Join(root, "secret", "a.go"), fn)
	writeFile(t, filepath.Join(root, "notes.md"), fn)
	writeFile(t, filepath.Join(root, "invalid.go"), fn+"\n\xff")
	outside := filepath.Join(t.TempDir(), "outside.go")
	writeFile(t, outside, fn)
	for alias, target := range map[string]string{"alias.go": "secret/a.go", "alias": "secret", "escape.go": outside} {
		if err := os.Symlink(target, filepath.Join(root, alias)); err != nil {
			t.Skip(err)
		}
	}
	for _, tc := range []struct {
		path, content string
		end           int
	}{
		{"escape.go", fn, 6}, {"alias.go", fn, 6}, {"alias/a.go", fn, 6}, {"notes.md", fn, 6}, {"invalid.go", fn, 6},
		{"internal/../internal/service.go", fn, 6},
		{"internal/service.go", strings.Replace(fn, "\t", "  ", 1), 6},
		{"internal/service.go", fnLabel, 7},
		{"internal/service.go", "[other] name\n" + fn, 6},
		{"internal/service.go", fn, 8}, {"internal/service.go", fn, 0}, {"internal/service.go", "  ", 1},
	} {
		resp := &search.Response{Results: []store.SearchResult{{FilePath: tc.path, Content: tc.content, StartLine: 1, EndLine: tc.end}}}
		LocateResults(t.Context(), resp, &store.Project{Name: "app", GitURL: "https://github.com/acme/app"})
		if got := resp.Results[0].LocalLines; got == nil || got.Status == store.LocalLinesConfirmed || got.StartLine != 0 || got.EndLine != 0 {
			t.Errorf("unexpected confirmation for %s (%q, end %d): %+v", tc.path, tc.content, tc.end, got)
		}
	}
}

func TestConflictingOrigins(t *testing.T) {
	for _, tc := range []struct{ origin, remote, id string }{
		{"https://host/org/app", "https://host/org/App", "app"},
		{"https://host/org/app", "", "remote:host/org/app"},
		{"https://host:8443/org/app", "https://host/8443/org/app", "app"},
		{"https://host/org/app", "https://host/other/app", "remote:host/org/app"},
		{"https://host/org/app", "https://host/org/app", "remote:host/other/app"},
		{"", "", "local:/repo/.git"},
	} {
		gi := gitmeta.Info{Origin: tc.origin, Identity: "remote:" + gitmeta.NormalizeRemote(tc.origin)}
		if tc.origin == "" {
			gi.Identity = tc.id
		}
		if sameRepository(gi, &store.Project{GitURL: tc.remote, Identity: tc.id}) {
			t.Errorf("accepted %+v", tc)
		}
	}
}
