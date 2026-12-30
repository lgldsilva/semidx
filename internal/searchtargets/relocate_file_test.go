package searchtargets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lgldsilva/semidx/internal/chunker"
	"github.com/lgldsilva/semidx/internal/store"
)

func TestReadLocalFile(t *testing.T) {
	root := t.TempDir()
	gitInit(t, root)
	writeFile(t, filepath.Join(root, "cmd", "auth.go"), fn)
	writeFile(t, filepath.Join(root, "bin.go"), "a\x00b")
	writeFile(t, filepath.Join(root, "big.go"), fn+strings.Repeat(" ", maxRelocateFileBytes))
	if err := os.Mkdir(filepath.Join(root, "dir.go"), 0700); err != nil {
		t.Fatal(err)
	}
	for path, reason := range map[string]string{
		"cmd/auth.go": "sensitive", "bin.go": "binary", "big.go": "larger", "dir.go": "regular",
		"missing.go": "not found", "../outside.go": "outside", filepath.Join(root, "file.go"): "outside",
		"git:0123abcd": "outside", "": "outside", "a.png": "source", ".git/data.go": "source",
	} {
		if data, got := readLocalFile(root, path); data != "" || !strings.Contains(got, reason) {
			t.Errorf("%q: got reason %q, want %q and no content", path, got, reason)
		}
	}
}

func TestReadSourceRechecksOpenedFile(t *testing.T) {
	root := t.TempDir()
	f, err := os.CreateTemp(root, "*.go")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	original := filepath.Join(root, "original.go")
	writeFile(t, original, fn)
	info, err := os.Stat(original)
	if err != nil {
		t.Fatal(err)
	}
	source := &changingFile{f, func() { t.Fatal("read a different file") }}
	if file, reason := readSource(source, info, root, "original.go"); file != "" || reason != "file changed while opening" {
		t.Fatalf("unexpected opening result: %q, %q", file, reason)
	}
}

func TestReadSourceLimitAfterGrowth(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "*.go")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxRelocateFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	if data, reason := readSource(f, info, filepath.Dir(f.Name()), filepath.Base(f.Name())); data != "" || !strings.Contains(reason, "larger") {
		t.Fatalf("unexpected reason %q", reason)
	}
}

func TestCheckoutAmbiguity(t *testing.T) {
	const origin = "https://example.org/app.git"
	for _, tc := range []string{"space", "multiple origins"} {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "app")
			args := [][]string{{"remote", "add", "origin", origin}}
			if tc == "space" {
				writeFile(t, filepath.Join(dir, "a.go"), fn)
				dir += " "
			} else {
				args = [][]string{{"remote", "add", "origin", "https://example.org/other.git"}, {"config", "--add", "remote.origin.url", origin}}
			}
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			gitInit(t, dir, args...)
			stubCwd(t, dir)
			if root, reason := checkoutRoot(t.Context(), &store.Project{GitURL: origin}); root != "" || reason == "" {
				t.Fatalf("accepted ambiguous checkout %q", root)
			}
		})
	}
}

func TestCRLFSymbol(t *testing.T) {
	source := strings.ReplaceAll(fn+"\n", "\n", "\r\n")
	chunks := chunker.ChunkFileAST("file.go", []byte(source), 4096)
	if len(chunks) != 1 {
		t.Fatalf("expected a single symbol, got %+v", chunks)
	}
	hit := &store.SearchResult{Content: chunks[0].Content, StartLine: chunks[0].StartLine, EndLine: chunks[0].EndLine}
	if got := locateInFile(hit, boundedLines(source)); got.StartLine != 1 || got.EndLine != 6 || got.Preview != fn {
		t.Fatalf("CRLF symbol %q: %+v", hit.Content, got)
	}
}
