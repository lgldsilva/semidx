package searchtargets

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/lgldsilva/semidx/internal/search"
	"github.com/lgldsilva/semidx/internal/store"
)

func TestRenderSearchJSONSingleProject(t *testing.T) {
	var buf bytes.Buffer
	err := RenderSearchJSON(&buf, []NamedResult{{
		Name: "app",
		Resp: &search.Response{
			Model: "bge-m3",
			Results: []store.SearchResult{{
				FilePath: "main.go", Content: "hit", Score: 0.9,
			}},
		},
	}}, nil)
	if err != nil || !strings.Contains(buf.String(), `"file": "main.go"`) {
		t.Fatalf("single = %q, %v", buf.String(), err)
	}
}

func TestRenderSearchJSONMultiProject(t *testing.T) {
	var buf bytes.Buffer
	err := RenderSearchJSON(&buf, []NamedResult{
		{Name: "a", Resp: &search.Response{Model: "m", Results: []store.SearchResult{{FilePath: "a.go", Score: 0.8}}}},
		{Name: "b", Resp: &search.Response{Model: "m", Fallback: true, Results: []store.SearchResult{{FilePath: "b.go", Score: 0.7}}}},
	}, []time.Duration{time.Millisecond, 2 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	if !strings.Contains(body, `"projects"`) || !strings.Contains(body, `"project": "a"`) || !strings.Contains(body, `"fallback": true`) {
		t.Fatalf("multi = %s", body)
	}
}

func TestRenderSearchJSONMultiProjectLocalLines(t *testing.T) {
	var buf bytes.Buffer
	err := RenderSearchJSON(&buf, []NamedResult{
		{Name: "a", Resp: &search.Response{Model: "m", Results: []store.SearchResult{{
			FilePath: "a.go", Score: 0.8, StartLine: 3, EndLine: 4,
			LocalLines: &store.LocalLines{Status: store.LocalLinesConfirmed, StartLine: 9, EndLine: 10},
		}}}},
		{Name: "b", Resp: &search.Response{Model: "m", Results: []store.SearchResult{{
			FilePath: "b.go", Score: 0.7,
			LocalLines: &store.LocalLines{Status: store.LocalLinesUnavailable, Reason: "the current directory is not a git checkout"},
		}}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	for _, want := range []string{
		`"start_line": 3`, `"local_lines": "confirmed"`, `"local_start_line": 9`, `"local_end_line": 10`,
		`"local_lines": "unavailable"`, `"local_lines_reason": "the current directory is not a git checkout"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("multi-project output lacks %s:\n%s", want, body)
		}
	}
	if strings.Count(body, "local_start_line") != 1 {
		t.Errorf("only the confirmed hit carries a local line:\n%s", body)
	}
}

// TestRenderSearchJSONWithoutLocalFields: rows of hits that were not relocated
// are byte-for-byte what they were before --local-lines existed.
func TestRenderSearchJSONWithoutLocalFields(t *testing.T) {
	var buf bytes.Buffer
	err := RenderSearchJSON(&buf, []NamedResult{
		{Name: "a", Resp: &search.Response{Model: "m", Results: []store.SearchResult{{FilePath: "a.go", Score: 0.8}}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "local_") {
		t.Errorf("unrelocated hits must add no local fields:\n%s", buf.String())
	}
}
