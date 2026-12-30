package searchtargets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lgldsilva/semidx/internal/chunker"
	"github.com/lgldsilva/semidx/internal/extract"
	"github.com/lgldsilva/semidx/internal/search"
	"github.com/lgldsilva/semidx/internal/store"
)

func locateInFile(hit *store.SearchResult, file string) *store.LocalLines {
	block, reason := prepareBlock(hit)
	if reason != "" {
		return unavailable(reason)
	}
	return block.locate(file)
}

func TestLocateRefusesExtractedText(t *testing.T) {
	root := checkoutFixture(t)
	for path, source := range map[string]string{
		"Button.vue":     "<template>\n  <button>Save <strong>changes</strong></button>\n</template>\n<!--\nSave changes\n-->",
		"view.jinja":     "{{ title }}\nSave changes",
		"view.hbs":       "{{ title }}\nSave changes",
		"sub/Dockerfile": "FROM base\nRUN build",
		"values.yaml":    "enabled: true",
	} {
		writeFile(t, filepath.Join(root, path), source)
		docs, err := extract.ExtractAll(path, []byte(source))
		if err != nil || len(docs) != 1 {
			t.Fatalf("%s: docs=%v err=%v", path, docs, err)
		}
		hit := lastHit(t, docs[0].Path, docs[0].Text)
		resp := &search.Response{Results: []store.SearchResult{hit}}
		LocateResults(t.Context(), resp, &store.Project{GitURL: "https://github.com/acme/app"})
		if got := resp.Results[0].LocalLines; got.Status != store.LocalLinesUnavailable || !strings.Contains(got.Reason, "extract") {
			t.Errorf("%s:%d: %+v", path, hit.StartLine, got)
		}
	}
}

func TestLocateUnusableBeforeFileLookup(t *testing.T) {
	checkoutFixture(t)
	resp := &search.Response{Results: []store.SearchResult{
		{FilePath: "missing.go", Content: fn},
		{FilePath: "missing.go", Content: fn, StartLine: 3, EndLine: 2},
		{FilePath: "missing.go", Content: fn, StartLine: 1, EndLine: 2},
	}}
	LocateResults(t.Context(), resp, &store.Project{GitURL: "https://github.com/acme/app"})
	for _, hit := range resp.Results {
		if got := hit.LocalLines; got.Status != store.LocalLinesUnavailable || !strings.Contains(got.Reason, "indexed") {
			t.Errorf("file lookup for invalid range %d-%d: %+v", hit.StartLine, hit.EndLine, got)
		}
	}
}

func TestLocalFileUserExclusions(t *testing.T) {
	root := checkoutFixture(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	config := filepath.Join(home, ".gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG", os.DevNull) // overrides git config only, never check-ignore
	writeFile(t, filepath.Join(home, "my ignores"), "service.go\n")
	writeFile(t, config, "[core]\n excludesFile = ~/my ignores\n ignoreCase = true\n")
	const path = "internal/service.go"
	if data, reason := readLocalFile(root, path); data != "" || !strings.Contains(reason, "ignored") {
		t.Errorf("global exclusion bypassed: %q", reason)
	}
	writeFile(t, filepath.Join(home, "my ignores"), "SERVICE.GO\n")
	if _, reason := readLocalFile(root, path); reason != "" {
		t.Errorf("unrelated global setting affected check-ignore: %q", reason)
	}
	writeFile(t, config, "broken [\n")
	if data, reason := readLocalFile(root, path); data != "" || reason == "" {
		t.Error("read file despite global config error")
	}
}

func TestLocateIntactRepositoryChunks(t *testing.T) {
	files, err := filepath.Glob("../../*/*/*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("repository sources: %v", err)
	}
	var total, confirmed int
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file := boundedLines(string(data))
		for _, c := range chunker.ChunkFile(path, data, 4000) {
			total++
			hit := &store.SearchResult{FilePath: path, Content: c.Content, StartLine: c.StartLine, EndLine: c.EndLine}
			got := locateInFile(hit, file)
			if got.Status != store.LocalLinesConfirmed {
				continue
			}
			confirmed++
			end := c.EndLine
			if header, body, _ := strings.Cut(c.Content, "\n"); astHeader.MatchString(header) && strings.HasPrefix(body, "\n") {
				end-- // splitSymbolChunks counts the preceding delimiter as a line
			}
			if got.StartLine != c.StartLine || got.EndLine != end {
				t.Errorf("%s:%d-%d confirmed at %d-%d (%q)", path, c.StartLine, c.EndLine, got.StartLine, got.EndLine, c.Content[:min(len(c.Content), 50)])
			}
		}
	}
	if confirmed == 0 {
		t.Fatal("no confirmed chunks")
	}
	t.Logf("%d files, %d chunks, %d confirmed", len(files), total, confirmed)
}

func TestLocateSymbolContinuation(t *testing.T) {
	const tail = "\tprintln(2)\n}"
	source := "package p\nfunc F() {\n\tprintln(\"" + strings.Repeat("a", 3967) + "\")\n" + tail
	hit := lastHit(t, "large.go", source)
	if hit.Content != "[func] F\n\n"+tail || hit.StartLine != 4 {
		t.Fatalf("expected a split before println(2), got %d-%d (%d bytes)", hit.StartLine, hit.EndLine, len(hit.Content))
	}
	if got := locateInFile(&hit, boundedLines(source)); got.Status != store.LocalLinesConfirmed || got.StartLine != 4 || got.EndLine != 5 || got.Preview != tail {
		t.Errorf("unique continuation: %+v", got)
	}
	if got := locateInFile(&hit, boundedLines(source+"\n// "+tail)); got.Status != store.LocalLinesAmbiguous {
		t.Errorf("repeated continuation: %+v", got)
	}
}

func TestLocateUnreliableSymbolContinuations(t *testing.T) {
	line := "\tprintln(\"" + strings.Repeat("a", 3967) + "\")\n"
	for _, body := range []string{
		line + line + "\tprintln(2)",                // third piece, after two retained delimiters
		"_ = `\n" + strings.Repeat("界", 1326) + "`", // UTF-8 cut leaves LF on the first piece
	} {
		source := "package p\nfunc F() {\n" + body + "\n}"
		hit := lastHit(t, "large.go", source)
		if got := locateInFile(&hit, boundedLines(source)); got.Status != store.LocalLinesUnavailable || !strings.Contains(got.Reason, "continuation") {
			t.Fatalf("uncertain continuation starting at indexed line %d: %+v", hit.StartLine, got)
		}
	}
}
