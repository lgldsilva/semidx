package search

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lgldsilva/semidx/internal/store"
)

// failWriter fails every Write, to exercise formatter error propagation.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func sampleResponse() *Response {
	return &Response{
		Project: &store.Project{Name: "demo", Path: "/repo"},
		Model:   "bge-m3",
		Results: []store.SearchResult{
			{FilePath: "src/auth.go", Content: "func Login() {\n  // jwt\n}", Score: 0.9123, StartLine: 12, EndLine: 14},
			{FilePath: "README.md", Content: "  \n# Title\nbody", Score: 0.5, StartLine: 3, EndLine: 5},
		},
	}
}

func TestHumanFormatterGolden(t *testing.T) {
	var buf bytes.Buffer
	if err := (HumanFormatter{}).Format(&buf, sampleResponse()); err != nil {
		t.Fatal(err)
	}
	const want = "--- Result 1 (semantic match) ---\n" +
		"File: src/auth.go:12-14\n" +
		"Score: 0.912 (rank score)\n" +
		"  12│ func Login() {\n" +
		"  13│   // jwt\n" +
		"  14│ }\n\n" +
		"--- Result 2 (semantic match) ---\n" +
		"File: README.md:3-5\n" +
		"Score: 0.500 (rank score)\n" +
		"   3│ # Title\n" +
		"   4│ body\n\n"
	if got := buf.String(); got != want {
		t.Errorf("human output mismatch:\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
}

func TestHumanFormatterKeywordGolden(t *testing.T) {
	// A keyword response labels every result "keyword match" (lexical scores are
	// ranks, not a similarity) and still shows file:line. Also covers a
	// single-line chunk and a zero start line clamped to 1.
	resp := &Response{
		Model:   "bge-m3",
		Keyword: true,
		Results: []store.SearchResult{
			{FilePath: "src/auth.go", Content: "func Login() {}", Score: 0.5, StartLine: 7, EndLine: 7},
			{FilePath: "notes.txt", Content: "todo", Score: 0.5, StartLine: 0, EndLine: 0},
		},
	}
	var buf bytes.Buffer
	if err := (HumanFormatter{}).Format(&buf, resp); err != nil {
		t.Fatal(err)
	}
	const want = "--- Result 1 (keyword match) ---\n" +
		"File: src/auth.go:7\n" +
		"Score: keyword match\n" +
		"   7│ func Login() {}\n\n" +
		"--- Result 2 (keyword match) ---\n" +
		"File: notes.txt:1\n" +
		"Score: keyword match\n" +
		"todo\n\n"
	if got := buf.String(); got != want {
		t.Errorf("keyword human output mismatch:\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
}

func TestGrepFormatterGolden(t *testing.T) {
	// Line numbers come from the stored chunk (SearchResult.StartLine); no file
	// read. This is the sgrep contract the daily workflow depends on.
	var buf bytes.Buffer
	if err := (GrepFormatter{ProjectPath: "/repo"}).Format(&buf, sampleResponse()); err != nil {
		t.Fatal(err)
	}
	const want = "/repo/src/auth.go:12:func Login() {\n" +
		"/repo/README.md:3:# Title\n"
	if got := buf.String(); got != want {
		t.Errorf("grep output mismatch:\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
}

func TestGrepFormatterZeroStartLine(t *testing.T) {
	var buf bytes.Buffer
	resp := &Response{
		Results: []store.SearchResult{
			{FilePath: "x.go", Content: "line", StartLine: 0},
		},
	}
	if err := (GrepFormatter{ProjectPath: "/p"}).Format(&buf, resp); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "/p/x.go:1:line\n" {
		t.Fatalf("grep zero line = %q", got)
	}
}

func TestGrepFormatterWriteError(t *testing.T) {
	if err := (GrepFormatter{ProjectPath: "/p"}).Format(failWriter{}, sampleResponse()); err == nil {
		t.Fatal("expected write error")
	}
}

func TestJSONFormatterNilProject(t *testing.T) {
	var buf bytes.Buffer
	resp := &Response{Model: "m", Results: []store.SearchResult{{FilePath: "a.go", Score: 1}}}
	if err := (JSONFormatter{}).Format(&buf, resp); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), `"project"`) {
		var out map[string]any
		_ = json.Unmarshal(buf.Bytes(), &out)
		if p, ok := out["project"].(string); ok && p != "" {
			t.Fatalf("expected empty project, got %q", p)
		}
	}
}

func TestHumanFormatterWriteError(t *testing.T) {
	if err := (HumanFormatter{}).Format(failWriter{}, sampleResponse()); err == nil {
		t.Fatal("expected the write error to propagate")
	}
}

func TestHumanFormatterNoLineNumbers(t *testing.T) {
	var buf bytes.Buffer
	fmtr := HumanFormatter{NoLineNums: true}
	if err := fmtr.Format(&buf, sampleResponse()); err != nil {
		t.Fatal(err)
	}
	const want = "--- Result 1 (semantic match) ---\n" +
		"File: src/auth.go:12-14\n" +
		"Score: 0.912 (rank score)\n" +
		"func Login() {\n  // jwt\n}\n\n" +
		"--- Result 2 (semantic match) ---\n" +
		"File: README.md:3-5\n" +
		"Score: 0.500 (rank score)\n" +
		"# Title\nbody\n\n"
	if got := buf.String(); got != want {
		t.Errorf("no-line-numbers output mismatch:\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
}

func TestPrefixLineNumbers(t *testing.T) {
	got := prefixLineNumbers("func Foo() {\n\tbar()\n\tbaz()\n}", 15, 4)
	const want = "  15│ func Foo() {\n  16│ \tbar()\n  17│ \tbaz()\n  18│ }"
	if got != want {
		t.Errorf("prefixLineNumbers mismatch:\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
}

func TestPrefixLineNumbersWideAutoPad(t *testing.T) {
	// When line numbers exceed the default padding, auto-expand.
	got := prefixLineNumbers("a\nb\nc", 9998, 4)
	if !strings.Contains(got, "9999│") && !strings.Contains(got, "10000│") {
		t.Errorf("expected auto-width padding for large line numbers, got:\n%s", got)
	}
}

func TestJSONFormatter(t *testing.T) {
	var buf bytes.Buffer
	resp := sampleResponse()
	resp.Fallback = true
	resp.Route = "fallback"
	resp.TookMS = 7
	if err := (JSONFormatter{}).Format(&buf, resp); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Project  string `json:"project"`
		Model    string `json:"model"`
		Route    string `json:"route"`
		Keyword  bool   `json:"keyword"`
		TookMS   int64  `json:"took_ms"`
		Fallback bool   `json:"fallback"`
		Results  []struct {
			File      string  `json:"file"`
			StartLine int     `json:"start_line"`
			EndLine   int     `json:"end_line"`
			Score     float64 `json:"score"`
			Content   string  `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if out.Project != "demo" || out.Model != "bge-m3" || out.Route != "fallback" || out.Keyword || out.TookMS != 7 || !out.Fallback {
		t.Errorf("json header wrong: %+v", out)
	}
	if len(out.Results) != 2 || out.Results[0].File != "src/auth.go" || out.Results[0].StartLine != 12 || out.Results[0].EndLine != 14 || out.Results[0].Score != 0.9123 {
		t.Errorf("json results wrong: %+v", out.Results)
	}
	// JSON keeps content raw (untrimmed), unlike the human preview.
	if out.Results[1].Content != "  \n# Title\nbody" {
		t.Errorf("json content should be raw, got %q", out.Results[1].Content)
	}
}

func TestTruncatePreviewRuneSafe(t *testing.T) {
	// "héllo" — é is 2 bytes; truncating at 2 bytes must not split it.
	got := truncatePreview("héllo world", 2)
	if !strings.HasSuffix(got, "...") {
		t.Errorf("expected ellipsis, got %q", got)
	}
	// The kept prefix must be valid UTF-8 (no broken rune).
	trimmed := strings.TrimSuffix(got, "...")
	for _, r := range trimmed {
		if r == '�' {
			t.Errorf("truncation produced invalid rune in %q", got)
		}
	}
}

func TestFirstNonEmptyLine(t *testing.T) {
	cases := map[string]string{
		"  \n\t\nhello\nworld": "hello",
		"first":                "first",
		"":                     "",
		"   ":                  "",
	}
	for in, want := range cases {
		if got := firstNonEmptyLine(in); got != want {
			t.Errorf("firstNonEmptyLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDegradedNotice(t *testing.T) {
	if got := DegradedNotice(&Response{}); got != "" {
		t.Errorf("non-degraded notice = %q, want empty", got)
	}
	resp := &Response{Degraded: true, Fallback: true, Keyword: true, RetryAfter: 2500 * time.Millisecond}
	got := DegradedNotice(resp)
	if !strings.Contains(got, "retry in ~3s") || !strings.Contains(got, "keyword results") {
		t.Errorf("degraded notice = %q", got)
	}
}

func TestRetrySeconds(t *testing.T) {
	cases := map[int64]int64{0: 1, -5: 1, 999: 1, 1000: 1, 1001: 2, 30000: 30}
	for ms, want := range cases {
		if got := RetrySeconds(ms); got != want {
			t.Errorf("RetrySeconds(%d) = %d, want %d", ms, got, want)
		}
	}
}

func TestJSONFormatterDegraded(t *testing.T) {
	var buf bytes.Buffer
	resp := sampleResponse()
	resp.Fallback = true
	resp.Keyword = true
	resp.Degraded = true
	resp.RetryAfter = 1500 * time.Millisecond
	if err := (JSONFormatter{}).Format(&buf, resp); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Degraded     bool  `json:"degraded"`
		RetryAfterMS int64 `json:"retry_after_ms"`
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if !out.Degraded || out.RetryAfterMS != 1500 {
		t.Errorf("degraded=%v retry_after_ms=%d, want true/1500", out.Degraded, out.RetryAfterMS)
	}
}

// relocatedResponse is sampleResponse after --local-lines: the first hit was
// confirmed 28 lines below its indexed place, the second was not found.
func relocatedResponse() *Response {
	resp := sampleResponse()
	resp.Results[0].Stale = true
	resp.Results[0].LocalLines = &store.LocalLines{Status: store.LocalLinesConfirmed, StartLine: 40, EndLine: 42}
	resp.Results[1].LocalLines = &store.LocalLines{Status: store.LocalLinesNotFound, Reason: "the indexed lines are not in the local file"}
	return resp
}

func TestHumanFormatterLocalLines(t *testing.T) {
	var buf bytes.Buffer
	if err := (HumanFormatter{}).Format(&buf, relocatedResponse()); err != nil {
		t.Fatal(err)
	}
	const want = "--- Result 1 (semantic match) ---\n" +
		"File: src/auth.go:12-14\n" +
		"Local: src/auth.go:40-42 — location confirmed in the current checkout\n" +
		"Stale: yes — file changed since indexing; re-read before editing\n" +
		"Score: 0.912 (rank score)\n" +
		"  40│ func Login() {\n" +
		"  41│   // jwt\n" +
		"  42│ }\n\n" +
		"--- Result 2 (semantic match) ---\n" +
		"File: README.md:3-5\n" +
		"Local: location not confirmed (the indexed lines are not in the local file)\n" +
		"Score: 0.500 (rank score)\n" +
		"# Title\nbody\n\n"
	if got := buf.String(); got != want {
		t.Errorf("human output mismatch:\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
}

func TestGrepFormatterLocalLines(t *testing.T) {
	var buf, warnings bytes.Buffer
	resp := relocatedResponse()
	resp.Results[0].LocalLines.Preview = resp.Results[0].Content
	resp.Results[0].Content = "[func] Login\n" + resp.Results[0].Content
	if err := (GrepFormatter{ProjectPath: "/repo", Warnings: &warnings}).Format(&buf, resp); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "/repo/src/auth.go:40:func Login() {\n" || !strings.Contains(warnings.String(), "location not confirmed") {
		t.Fatalf("grep output %q, warnings %q", buf.String(), warnings.String())
	}
}

func TestUnknownIndexedLocation(t *testing.T) {
	var buf bytes.Buffer
	resp := relocatedResponse()
	resp.Results = resp.Results[1:]
	resp.Results[0].StartLine = 0
	if err := (HumanFormatter{}).Format(&buf, resp); err != nil || !strings.Contains(buf.String(), "README.md (no indexed line)") {
		t.Errorf("unknown line: %v, %q", err, buf.String())
	}
}

func TestJSONFormatterLocalLines(t *testing.T) {
	var buf bytes.Buffer
	if err := (JSONFormatter{}).Format(&buf, relocatedResponse()); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Results []map[string]json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if len(out.Results) != 2 {
		t.Fatalf("results = %d, want 2", len(out.Results))
	}
	confirmed, missing := out.Results[0], out.Results[1]
	// The indexed fields stay as they were; the local fields are added.
	for key, want := range map[string]string{
		"start_line": "12", "end_line": "14", "stale": "true",
		"local_lines": `"confirmed"`, "local_start_line": "40", "local_end_line": "42",
	} {
		if got := string(confirmed[key]); got != want {
			t.Errorf("confirmed hit %s = %s, want %s", key, got, want)
		}
	}
	if _, ok := confirmed["local_lines_reason"]; ok {
		t.Errorf("a confirmed hit carries no reason: %s", confirmed["local_lines_reason"])
	}
	for key, want := range map[string]string{
		"start_line": "3", "end_line": "5",
		"local_lines": `"not_found"`, "local_lines_reason": `"the indexed lines are not in the local file"`,
	} {
		if got := string(missing[key]); got != want {
			t.Errorf("unconfirmed hit %s = %s, want %s", key, got, want)
		}
	}
	for _, key := range []string{"local_start_line", "local_end_line"} {
		if _, ok := missing[key]; ok {
			t.Errorf("an unconfirmed hit must not carry %s: %s", key, missing[key])
		}
	}
}

func TestJSONFormatterUnrelocatedHasNoLocalFields(t *testing.T) {
	var buf bytes.Buffer
	if err := (JSONFormatter{}).Format(&buf, sampleResponse()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "local_") {
		t.Errorf("hits that were not relocated must add no local fields:\n%s", buf.String())
	}
}

func TestLocalLinesPreviewAddresses(t *testing.T) {
	resp := relocatedResponse()
	resp.Results[0].Content = " \r\n\treturn x\r\n}"
	resp.Results[1].Content = "[func] Verify\nfunc Verify() {}"
	resp.Results[1].StartLine, resp.Results[1].EndLine = 1, 1
	var human, grep bytes.Buffer
	if err := (HumanFormatter{}).Format(&human, resp); err != nil {
		t.Fatal(err)
	}
	if err := (GrepFormatter{}).Format(&grep, resp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "  41│ return x") || !strings.Contains(grep.String(), ":41:return x\n") {
		t.Errorf("wrong line after leading blank: %q / %q", human.String(), grep.String())
	}
	if strings.Contains(human.String(), "│ [func]") || strings.Contains(human.String(), "2│ func Verify") {
		t.Errorf("numbered unconfirmed AST label: %q", human.String())
	}
}
