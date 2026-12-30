package searchtargets

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/lgldsilva/semidx/internal/gitexec"
	"github.com/lgldsilva/semidx/internal/gitmeta"
	"github.com/lgldsilva/semidx/internal/search"
	"github.com/lgldsilva/semidx/internal/store"
)

// LocateResults annotates remote hits without changing the server's ranges.
// It returns the verified worktree root for grep output. Grouping by path
// lets us read each file once without retaining a checkout's worth of data.
func LocateResults(ctx context.Context, resp *search.Response, p *store.Project) string {
	if resp == nil || len(resp.Results) == 0 {
		return ""
	}
	root, reason := checkoutRoot(ctx, p)
	byPath := make(map[string][]localBlock)
	for i := range resp.Results {
		hit := &resp.Results[i]
		if root == "" {
			hit.LocalLines = unavailable(reason)
			continue
		}
		block, refusal := prepareBlock(hit)
		if refusal != "" {
			hit.LocalLines = unavailable(refusal)
			continue
		}
		byPath[hit.FilePath] = append(byPath[hit.FilePath], block)
	}
	for path, blocks := range byPath {
		file, refusal := readLocalFile(root, path)
		for _, block := range blocks {
			if refusal != "" {
				block.hit.LocalLines = unavailable(refusal)
			} else {
				block.hit.LocalLines = block.locate(file)
			}
		}
	}
	return root
}

func checkoutRoot(ctx context.Context, p *store.Project) (root, reason string) {
	if p == nil {
		return "", "the hit has no project to check the checkout against"
	}
	cwd, err := osGetwd()
	if err != nil {
		return "", "the current directory could not be determined"
	}
	gi := gitmeta.Resolve(ctx, cwd)
	if !gi.IsGit || gi.Toplevel == "" {
		return "", "the current directory is not a git checkout"
	}
	if !sameRepository(gi, p) || !verifiedCheckout(ctx, cwd, gi) {
		return "", fmt.Sprintf("the current checkout is not the repository of project %q", p.Name)
	}
	return gi.Toplevel, ""
}

// Resolve trims Git output and reads one configured URL. Before using the
// root for file access, require it to contain cwd and require Git's complete
// list of fetch URLs to be exactly that one origin, without rewriting.
func verifiedCheckout(ctx context.Context, cwd string, gi gitmeta.Info) bool {
	real, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(gi.Toplevel, real)
	if err != nil || !filepath.IsLocal(rel) || strings.ContainsAny(gi.Origin, "\r\n") {
		return false
	}
	urls, _, err := gitexec.RunStdin(ctx, real, "", "remote", "get-url", "--all", "origin")
	return err == nil && urls == gi.Origin+"\n"
}

// Project selection allows name and path fallbacks. Neither authorizes file
// reads. Require a remote origin and agreement of all supplied Git locators.
func sameRepository(gi gitmeta.Info, p *store.Project) bool {
	origin := originKey(gi.Origin)
	if origin == "" || !projectOriginMatches(*p, gitmeta.CanonicalOrigin(gi.Origin)) {
		return false
	}
	if strings.HasPrefix(p.Identity, "remote:") && p.Identity != gi.Identity {
		return false
	}
	// Identity alone has lost path case and cannot prove the origin.
	return originKey(p.GitURL) == origin
}

// CanonicalOrigin folds path case and maps host:port to host/port. Keep
// both distinctions here without changing how existing projects are keyed.
func originKey(raw string) string {
	raw = gitmeta.RedactURL(raw)
	var host, path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.RawQuery != "" || u.Fragment != "" {
			return ""
		}
		host, path = u.Host, strings.TrimPrefix(u.EscapedPath(), "/")
	} else {
		host, path, _ = strings.Cut(raw, ":") // redacted scp syntax
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	if host == "" || path == "" || strings.ContainsAny(host, "/\\") {
		return ""
	}
	return strings.ToLower(host) + "/" + path
}

// The AST chunker prepends a label outside the indexed line range. Only
// discard a known label when the range independently proves one extra line.
var astHeader = regexp.MustCompile(`^\[(func|method|type|class|interface|enum|record|block|struct|impl|module|protocol)\] \S+$`)

type localBlock struct {
	hit   *store.SearchResult
	text  string
	exact bool
}

func prepareBlock(hit *store.SearchResult) (localBlock, string) {
	if strings.TrimSpace(hit.Content) == "" {
		return localBlock{}, "no indexed lines to locate"
	}
	if hit.StartLine < 1 || hit.EndLine < hit.StartLine {
		return localBlock{}, "no indexed line range"
	}
	block, exact := indexedBlock(hit.Content, hit.EndLine-hit.StartLine+1)
	if block == "" {
		return localBlock{}, "incomplete indexed block"
	}
	return localBlock{hit, block, exact}, ""
}

func (b localBlock) locate(file string) *store.LocalLines {
	// splitSymbolChunks leaves the preceding LF on a continuation. It is
	// a delimiter, not a blank line. Check uniqueness without that LF.
	block := b.text
	if b.exact {
		block = strings.TrimPrefix(block, "\n")
	}
	pos := findBlock(file, block, b.exact)
	if pos < 0 {
		return &store.LocalLines{Status: store.LocalLinesNotFound, Reason: "the indexed lines are not in the local file"}
	}
	// Oversized lines can be split mid-line. Even a partial second
	// occurrence could be the indexed fragment. Include overlaps.
	if strings.Index(file, block) != strings.LastIndex(file, block) {
		return &store.LocalLines{Status: store.LocalLinesAmbiguous, Reason: "the indexed lines appear more than once in the local file"}
	}
	start := strings.Count(file[:pos], "\n") + 1
	// Prior splits can inflate the indexed start. trimRuneBoundary may
	// also leave the LF on the previous piece before a non-ASCII run.
	if b.exact && start != b.hit.StartLine && (b.text[0] == '\n' || b.text[0] >= utf8.RuneSelf) {
		return unavailable("a possible symbol continuation has an unreliable indexed line")
	}
	return &store.LocalLines{Status: store.LocalLinesConfirmed, StartLine: start, EndLine: start + strings.Count(block, "\n"), Preview: block}
}

// Only AST symbols retain their outer whitespace. The fallback scanner
// keeps each LF and the accumulator adds another. Require every separator
// to agree with the indexed height, never collapse arbitrary blank lines.
func indexedBlock(content string, height int) (block string, exact bool) {
	block = strings.TrimSuffix(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	breaks := strings.Count(block, "\n")
	header, body, _ := strings.Cut(block, "\n")
	switch {
	case astHeader.MatchString(header):
		// A split symbol may end in LF or contain only its label.
		// A label followed by a double LF can also be ordinary code.
		if breaks != height || strings.HasSuffix(content, "\n") || (height == 2 && strings.HasPrefix(body, "\n")) {
			return "", false
		}
		block, exact = strings.TrimSuffix(body, "\r"), true
	case breaks == height-1:
		// Already one line per source line.
	case breaks%2 == 0 && breaks/2 == height-1 && strings.Count(block, "\n\n") == height-1:
		block = strings.ReplaceAll(block, "\n\n", "\n")
		for line := range strings.SplitSeq(block, "\n") {
			if strings.TrimSpace(line) == "" {
				return "", false // blank lines terminate fallback chunks
			}
		}
	default:
		return "", false
	}
	if strings.TrimSpace(block) == "" {
		return "", false
	}
	return block, exact
}

// Return the preceding LF. Only whitespace outside the block may have
// been lost to TrimSpace, never whitespace on an interior line.
func findBlock(file, block string, exact bool) int {
	if exact {
		return strings.Index(file, "\n"+block+"\n")
	}
	for offset := 0; offset < len(file); {
		i := strings.Index(file[offset:], block)
		if i < 0 {
			break
		}
		i += offset
		start := strings.LastIndexByte(file[:i], '\n')
		tail, _, _ := strings.Cut(file[i+len(block):], "\n")
		if start >= 0 && strings.TrimSpace(file[start+1:i]) == "" && strings.TrimSpace(tail) == "" {
			return start
		}
		// A second occurrence on the same line cannot start a full block.
		end := strings.IndexByte(file[i:], '\n')
		if end < 0 {
			break
		}
		offset = i + end + 1
	}
	return -1
}

func unavailable(reason string) *store.LocalLines {
	return &store.LocalLines{Status: store.LocalLinesUnavailable, Reason: reason}
}
