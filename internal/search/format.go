package search

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lgldsilva/semidx/internal/store"
)

// Formatter renders a search Response to a writer.
type Formatter interface {
	Format(w io.Writer, resp *Response) error
}

// HumanFormatter renders numbered result blocks with a content preview.
// Preview is the max preview length in bytes (<= 0 means 500). LineNumbers
// controls whether line numbers are prepended to each content line.
type HumanFormatter struct {
	Preview    int
	NoLineNums bool // suppress per-line line numbers in content output
	LineNumPad int  // padding width for line numbers (<= 0 means auto: 4)
}

func (f HumanFormatter) Format(w io.Writer, resp *Response) error {
	preview := f.Preview
	if preview <= 0 {
		preview = 500
	}
	pad := f.LineNumPad
	if pad <= 0 {
		pad = 4
	}
	for i, r := range resp.Results {
		if err := f.formatResult(w, i, r, resp.Keyword, preview, pad); err != nil {
			return err
		}
	}
	return nil
}

// formatResult renders a single result block (header + file:line + content).
// Extracted from Format to keep cognitive complexity below the SonarQube gate.
func (f HumanFormatter) formatResult(w io.Writer, i int, r store.SearchResult, keyword bool, preview, pad int) error {
	if err := writeResultHeader(w, i, r, keyword); err != nil {
		return err
	}
	return f.writeResultBody(w, r, preview, pad)
}

// writeResultHeader prints the --- Result N --- block plus File/Stale/Score/Confidence lines.
func writeResultHeader(w io.Writer, i int, r store.SearchResult, keyword bool) error {
	label := matchLabel(keyword, r.Score)
	if r.Source == "graph" {
		if r.GraphDepth > 0 {
			label = fmt.Sprintf("graph d=%d", r.GraphDepth)
		} else {
			label = "graph match"
		}
	} else if r.Content == "" && r.FilePath != "" {
		label = "(graph match)"
	}
	if _, err := fmt.Fprintf(w, "--- Result %d (%s) ---\n", i+1, label); err != nil {
		return err
	}
	location := formatLoc(r.FilePath, r.StartLine, r.EndLine)
	if r.LocalLines != nil && r.StartLine < 1 {
		location = r.FilePath + " (no indexed line)"
	}
	if _, err := fmt.Fprintf(w, "File: %s\n", location); err != nil {
		return err
	}
	if r.LocalLines != nil {
		if _, err := fmt.Fprintf(w, "Local: %s\n", describeLocalLines(r.FilePath, r.LocalLines)); err != nil {
			return err
		}
	}
	if r.Stale {
		if _, err := fmt.Fprintf(w, "Stale: yes — file changed since indexing; re-read before editing\n"); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "Score: %s\n", humanScore(keyword, r.Score)); err != nil {
		return err
	}
	if conf := formatConfidence(r.Confidence, r.Symbol); conf != "" {
		if _, err := fmt.Fprintf(w, "Confidence: %s\n", conf); err != nil {
			return err
		}
	}
	return nil
}

// writeResultBody prints the (optionally line-numbered) content preview.
func (f HumanFormatter) writeResultBody(w io.Writer, r store.SearchResult, preview, pad int) error {
	body, line := previewLocation(r)
	content := truncatePreview(body, preview)
	if f.NoLineNums || line < 1 || r.EndLine < r.StartLine {
		_, err := fmt.Fprintf(w, "%s\n\n", content)
		return err
	}
	_, err := fmt.Fprintf(w, "%s\n\n", prefixLineNumbers(content, line, pad))
	return err
}

// Both preview formats trim leading whitespace. Count skipped lines so
// the first visible line still points to its exact place in the checkout.
func previewLocation(r store.SearchResult) (string, int) {
	ll := r.LocalLines
	if ll == nil {
		return r.Content, r.StartLine
	}
	if ll.Status != store.LocalLinesConfirmed {
		return r.Content, 0 // no reliable local numbers for this preview
	}
	body := ll.Preview
	if body == "" {
		body = r.Content
	}
	visible := strings.TrimLeftFunc(body, unicode.IsSpace)
	skipped := strings.Count(body[:len(body)-len(visible)], "\n")
	return visible, ll.StartLine + skipped
}

func describeLocalLines(path string, ll *store.LocalLines) string {
	if ll.Status == store.LocalLinesConfirmed {
		return formatLoc(strings.ReplaceAll(path, `\`, "/"), ll.StartLine, ll.EndLine) + " — location confirmed in the current checkout"
	}
	return fmt.Sprintf("location not confirmed (%s)", ll.Reason)
}

// formatConfidence renders the v2 confidence tag for human output: empty when
// absent or AMBIGUOUS (the default), "EXTRACTED (SymbolName)" when a symbol is
// attached, or just the tag otherwise. Keeps the existing output stable when no
// classification is present.
func formatConfidence(confidence, symbol string) string {
	if confidence == "" || confidence == "AMBIGUOUS" {
		return ""
	}
	if symbol != "" {
		return confidence + " (" + symbol + ")"
	}
	return confidence
}

func humanScore(keyword bool, score float64) string {
	if keyword {
		return "keyword match"
	}
	// Retrieval scores are ordinal within a result set, not calibrated
	// probabilities. Do not present normalized scores as confidence percentages.
	return fmt.Sprintf("%.3f (rank score)", score)
}

// prefixLineNumbers prepends padded line numbers to each line of content,
// starting at startLine. The format is "NNNN│ " where NNNN is right-justified.
func prefixLineNumbers(content string, startLine, padWidth int) string {
	lines := strings.Split(content, "\n")
	// Trim trailing empty line from split (content never ends with \n after trim)
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	maxLine := startLine + len(lines) - 1
	// Compute padding based on the widest line number
	width := padWidth
	if w := len(fmt.Sprintf("%d", maxLine)); w > width {
		width = w
	}
	var b strings.Builder
	b.Grow(len(content) + len(lines)*(width+3)) // "NNNN│ " per line
	for i, l := range lines {
		fmt.Fprintf(&b, "%*d│ %s\n", width, startLine+i, l)
	}
	return strings.TrimRight(b.String(), "\n")
}

// GrepFormatter emits only usable addresses. With --local-lines, report
// unconfirmed hits separately so editors never jump to a guessed line.
type GrepFormatter struct {
	ProjectPath string
	Warnings    io.Writer
}

func (f GrepFormatter) Format(w io.Writer, resp *Response) error {
	for _, r := range resp.Results {
		if ll := r.LocalLines; ll != nil && ll.Status != store.LocalLinesConfirmed {
			if f.Warnings != nil {
				if _, err := fmt.Fprintf(f.Warnings, "[warn] %q: %s\n", r.FilePath, describeLocalLines(r.FilePath, ll)); err != nil {
					return err
				}
			}
			continue
		}
		path := r.FilePath
		if r.LocalLines != nil {
			path = strings.ReplaceAll(path, `\`, "/")
		}
		full := filepath.Join(f.ProjectPath, path)
		body, line := previewLocation(r)
		if _, err := fmt.Fprintf(w, "%s:%d:%s\n", full, max(1, line), firstNonEmptyLine(body)); err != nil {
			return err
		}
	}
	return nil
}

// JSONFormatter renders machine-readable output.
type JSONFormatter struct{}

func (JSONFormatter) Format(w io.Writer, resp *Response) error {
	type row struct {
		File       string  `json:"file"`
		StartLine  int     `json:"start_line"`
		EndLine    int     `json:"end_line"`
		Score      float64 `json:"score"`
		Content    string  `json:"content"`
		Confidence string  `json:"confidence,omitempty"`
		Symbol     string  `json:"symbol,omitempty"`
		Stale      bool    `json:"stale,omitempty"`
		IndexedAt  string  `json:"indexed_at,omitempty"`
		Source     string  `json:"source,omitempty"`
		GraphDepth int     `json:"graph_depth,omitempty"`
		*store.LocalLines
	}
	out := struct {
		Project      string `json:"project"`
		Model        string `json:"model"`
		Route        string `json:"route,omitempty"`
		Fallback     bool   `json:"fallback"`
		Keyword      bool   `json:"keyword"`
		Degraded     bool   `json:"degraded"`
		RetryAfterMS int64  `json:"retry_after_ms"`
		// FallbackReason explains a degraded search ("<provider>: <class>");
		// empty for keyword searches the user asked for.
		FallbackReason string `json:"fallback_reason,omitempty"`
		TookMS         int64  `json:"took_ms"`
		Results        []row  `json:"results"`
	}{
		Model: resp.Model, Route: resp.Route, Fallback: resp.Fallback, Keyword: resp.Keyword,
		Degraded: resp.Degraded, RetryAfterMS: resp.RetryAfter.Milliseconds(),
		FallbackReason: resp.FallbackReason,
		TookMS:         resp.TookMS,
		Results:        []row{},
	}
	if resp.Project != nil {
		out.Project = resp.Project.Name
	}
	for _, r := range resp.Results {
		indexedAt := ""
		if !r.IndexedAt.IsZero() {
			indexedAt = r.IndexedAt.UTC().Format(time.RFC3339)
		}
		out.Results = append(out.Results, row{
			File: r.FilePath, StartLine: r.StartLine, EndLine: r.EndLine,
			Score: r.Score, Content: r.Content,
			Confidence: r.Confidence, Symbol: r.Symbol,
			Stale: r.Stale, IndexedAt: indexedAt,
			Source: r.Source, GraphDepth: r.GraphDepth,
			LocalLines: r.LocalLines,
		})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// DegradedNotice returns the one-line warning CLI commands print (on stderr)
// when a response is degraded — the embedding circuit was open and keyword
// results were served instead. Empty when the response is not degraded.
func DegradedNotice(resp *Response) string {
	if !resp.Degraded {
		return ""
	}
	reason := ""
	if resp.FallbackReason != "" {
		reason = " (" + resp.FallbackReason + ")"
	}
	return fmt.Sprintf("[warn] embedding temporarily unavailable%s — keyword results; retry in ~%ds",
		reason, RetrySeconds(resp.RetryAfter.Milliseconds()))
}

// RetrySeconds converts a retry-after hint in milliseconds to whole seconds
// for display, rounding up and flooring at 1 so the hint never reads "~0s".
func RetrySeconds(ms int64) int64 {
	secs := int64(math.Ceil(float64(ms) / 1000))
	if secs < 1 {
		secs = 1
	}
	return secs
}

// matchLabel renders the per-result relevance label: cosine similarity as a
// percentage for a vector match, or "keyword match" when the response came from
// keyword search (its scores are lexical rank values, not a similarity).
func matchLabel(keyword bool, _ float64) string {
	if keyword {
		return "keyword match"
	}
	return "semantic match"
}

// formatLoc renders "path:line" (or "path:start-end" for a multi-line chunk),
// clamping an unknown/zero start line to 1 to match the grep output contract.
func formatLoc(path string, start, end int) string {
	if start < 1 {
		start = 1
	}
	if end > start {
		return fmt.Sprintf("%s:%d-%d", path, start, end)
	}
	return fmt.Sprintf("%s:%d", path, start)
}

// firstNonEmptyLine returns the first non-blank line of content, trimmed.
func firstNonEmptyLine(content string) string {
	for _, l := range strings.Split(content, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			return t
		}
	}
	return ""
}

// truncatePreview trims s and caps it at max bytes without splitting a rune.
func truncatePreview(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	end := max
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "..."
}
