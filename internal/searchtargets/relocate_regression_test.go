package searchtargets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lgldsilva/semidx/internal/chunker"
	"github.com/lgldsilva/semidx/internal/search"
	"github.com/lgldsilva/semidx/internal/store"
)

func lastHit(t *testing.T, path, source string) store.SearchResult {
	t.Helper()
	chunks := chunker.ChunkFile(path, []byte(source), 4000)
	if len(chunks) == 0 {
		t.Fatal("expected a chunk")
	}
	c := chunks[len(chunks)-1]
	return store.SearchResult{FilePath: path, Content: c.Content, StartLine: c.StartLine, EndLine: c.EndLine}
}

func TestLocateChunkerBlocks(t *testing.T) {
	const yaml = "enabled: true\n\nworker:\n\n  enabled: true\n"
	const sql = "  SELECT id\n  FROM users;  \n"
	for _, tc := range []struct {
		path, source, file string
		status             store.LocalLinesStatus
		start, end         int
	}{
		{"values.yaml", yaml, yaml, store.LocalLinesAmbiguous, 0, 0},
		{"values.yaml", yaml, "worker:\n  enabled: true\t\n", store.LocalLinesConfirmed, 2, 2},
		{"query.sql", sql, filler(30) + sql, store.LocalLinesConfirmed, 31, 32},
		{"query.sql", strings.ReplaceAll(sql, "\n", "\r\n"), sql, store.LocalLinesConfirmed, 1, 2},
		{"query.sql", sql, sql + strings.TrimSpace(sql), store.LocalLinesAmbiguous, 0, 0},
		{"query.sql", sql, "SELECT id\nFROM users;", store.LocalLinesNotFound, 0, 0},
		{"query.sql", sql, "SELECT id\n\n  FROM users;", store.LocalLinesNotFound, 0, 0},
		{"Dockerfile", "FROM x\nRUN y\nRUN z", "FROM x\r\nRUN y\r\nRUN z", store.LocalLinesConfirmed, 1, 3},
		{"query.sql", "[func] name\nSELECT id", "[func] name\nSELECT id\n\nSELECT id", store.LocalLinesUnavailable, 0, 0},
		{"query.sql", "a\na", "  a\na\na  ", store.LocalLinesAmbiguous, 0, 0},
	} {
		hit := lastHit(t, tc.path, tc.source)
		got := locateInFile(&hit, boundedLines(tc.file))
		if got.Status != tc.status || got.StartLine != tc.start || got.EndLine != tc.end {
			t.Errorf("%s %q in %q: %+v, want %s %d-%d", tc.path, hit.Content, tc.file, got, tc.status, tc.start, tc.end)
		}
	}
}

func TestSplitLineCannotConfirmAnotherLine(t *testing.T) {
	source := "  SELECT 1;\n\n" + strings.Repeat("x", 4000) + "SELECT 1;\n"
	hit := lastHit(t, "query.sql", source)
	if hit.Content != "SELECT 1;" || hit.StartLine != 3 {
		t.Fatalf("expected a fragment from line 3, got %+v", hit)
	}
	if got := locateInFile(&hit, boundedLines(source)); got.Status != store.LocalLinesAmbiguous || got.StartLine != 0 {
		t.Fatalf("confirmed a different line for a fragment: %+v", got)
	}
}

func TestLegacyLocalPreview(t *testing.T) {
	root := checkoutFixture(t)
	const source = "SELECT id\nFROM users;\n"
	writeFile(t, filepath.Join(root, "internal/query.sql"), filler(30)+source)
	for _, path := range []string{"internal/query.sql", `internal\query.sql`} {
		hit := lastHit(t, path, source)
		resp := &search.Response{Results: []store.SearchResult{hit}}
		LocateResults(t.Context(), resp, &store.Project{GitURL: "https://github.com/acme/app"})
		var human, grep strings.Builder
		if err := (search.HumanFormatter{}).Format(&human, resp); err != nil {
			t.Fatal(err)
		}
		if err := (search.GrepFormatter{ProjectPath: root}).Format(&grep, resp); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(human.String(), "internal/query.sql:31-32") || !strings.Contains(human.String(), "31│ SELECT id\n  32│ FROM users;") ||
			grep.String() != filepath.Join(root, "internal/query.sql")+":31:SELECT id\n" {
			t.Errorf("%q: %q / %q", path, human.String(), grep.String())
		}
		if r := resp.Results[0]; r.Content != hit.Content || r.FilePath != path {
			t.Errorf("changed indexed result: %+v", r)
		}
	}
}

func TestLocalFileExclusions(t *testing.T) {
	root := checkoutFixture(t)
	const path = "internal/appsettings.Development.json"
	writeFile(t, filepath.Join(root, path), "{}")
	writeFile(t, filepath.Join(root, "internal/.gitignore"), "*.json\n")
	for _, p := range []string{path, `internal\appsettings.Development.json`, `internal\..\internal\service.go`, `\internal\service.go`, `C:\internal\service.go`} {
		if data, reason := readLocalFile(root, p); data != "" || reason == "" {
			t.Errorf("read excluded path %q", p)
		}
	}
	writeFile(t, filepath.Join(root, ".git/config"), "broken [\n")
	if data, reason := readLocalFile(root, "internal/service.go"); data != "" || reason == "" {
		t.Error("read file when Git failed")
	}
}

func TestLegacyLocalPath(t *testing.T) {
	root := checkoutFixture(t)
	const path = `internal\service.go`
	if data, reason := readLocalFile(root, path); reason != "" || !strings.Contains(data, fn) {
		t.Errorf("legacy path refused: %s", reason)
	}
	if filepath.Separator == '/' {
		writeFile(t, filepath.Join(root, path), fn)
		if data, reason := readLocalFile(root, path); reason == "" || data != "" {
			t.Error("read ambiguous literal backslash path")
		}
	}
}

// Change the file deterministically between the first read and the final stat.
type changingFile struct {
	*os.File
	change func()
}

func (f *changingFile) Read(b []byte) (int, error) {
	n, err := f.File.Read(b)
	if f.change != nil {
		f.change()
		f.change = nil
	}
	return n, err
}

func TestReadSourceChanged(t *testing.T) {
	for _, change := range []string{"size", "mtime", "replacement"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.go")
			writeFile(t, path, fn)
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			source := &changingFile{f, func() {
				switch change {
				case "size":
					writeFile(t, path, fn+"\n")
					err = os.Chtimes(path, info.ModTime(), info.ModTime())
				case "mtime":
					err = os.Chtimes(path, info.ModTime(), info.ModTime().Add(time.Hour))
				case "replacement":
					writeFile(t, path+".new", fn)
					err = os.Rename(path+".new", path)
				}
				if err != nil {
					t.Fatal(err)
				}
			}}
			if data, reason := readSource(source, info, filepath.Dir(path), filepath.Base(path)); data != "" || reason == "" {
				t.Fatal("accepted changed source")
			}
		})
	}
}

func TestSplitSymbolCannotConfirmQuotedHeader(t *testing.T) {
	const source = "package a\nvar s = `\n[func] F\nfunc F() {\n`\nfunc F() {\n\n println(1)\n}\n"
	for _, c := range chunker.ChunkFile("a.go", []byte(source), 29) {
		if c.StartLine != 6 || c.Content != "[func] F\nfunc F() {\n" {
			continue
		}
		hit := &store.SearchResult{Content: c.Content, StartLine: c.StartLine, EndLine: c.EndLine}
		if got := locateInFile(hit, boundedLines(source)); got.Status == store.LocalLinesConfirmed {
			t.Fatalf("confirmed quoted header: %+v", got)
		}
		return
	}
	t.Fatal("expected a split AST chunk with a trailing newline")
}

func TestSplitHeaderAloneCannotConfirm(t *testing.T) {
	name := strings.Repeat("A", 4000-len("[func] "))
	source := "package a\nconst s = `\n  [func] " + name + "\n`\nfunc " + name + "() {}\n"
	for _, c := range chunker.ChunkFile("a.go", []byte(source), 4000) {
		if c.StartLine == 5 && c.Content == "[func] "+name {
			hit := &store.SearchResult{Content: c.Content, StartLine: c.StartLine, EndLine: c.EndLine}
			if got := locateInFile(hit, boundedLines(source)); got.Status == store.LocalLinesConfirmed {
				t.Fatalf("confirmed a synthetic header at %d", got.StartLine)
			}
			return
		}
	}
	t.Fatal("expected a split header")
}
