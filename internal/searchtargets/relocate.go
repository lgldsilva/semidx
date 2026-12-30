package searchtargets

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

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
	byPath := make(map[string][]*store.SearchResult)
	for i := range resp.Results {
		hit := &resp.Results[i]
		switch {
		case root == "":
			hit.LocalLines = unavailable(reason)
		case strings.TrimSpace(hit.Content) == "":
			hit.LocalLines = unavailable("no indexed lines to locate")
		default:
			byPath[hit.FilePath] = append(byPath[hit.FilePath], hit)
		}
	}
	for path, hits := range byPath {
		file, refusal := readLocalFile(root, path)
		for _, hit := range hits {
			if refusal != "" {
				hit.LocalLines = unavailable(refusal)
			} else {
				hit.LocalLines = locateInFile(hit, file)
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
	if p.GitURL == "" {
		return p.Identity == "remote:"+origin
	}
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

func locateInFile(hit *store.SearchResult, file string) *store.LocalLines {
	if hit.StartLine < 1 || hit.EndLine < hit.StartLine {
		return unavailable("no indexed line range")
	}
	block := strings.TrimSuffix(strings.ReplaceAll(hit.Content, "\r\n", "\n"), "\n")
	height := hit.EndLine - hit.StartLine + 1
	header, body, _ := strings.Cut(block, "\n")
	skip := strings.Count(block, "\n") == height && astHeader.MatchString(header)
	if skip {
		// ChunkFileAST splits on LF, leaving the last CR of a CRLF symbol.
		block = strings.TrimSuffix(body, "\r")
	}
	if strings.Count(block, "\n")+1 != height || strings.TrimSpace(block) == "" {
		return unavailable("incomplete indexed block")
	}

	// Include both line boundaries. Resume one byte after the first match
	// to catch overlapping runs too (e.g. two identical lines out of three).
	needle := "\n" + block + "\n"
	pos := strings.Index(file, needle)
	if pos < 0 {
		return &store.LocalLines{Status: store.LocalLinesNotFound, Reason: "the indexed lines are not in the local file"}
	}
	if strings.Contains(file[pos+1:], needle) {
		return &store.LocalLines{Status: store.LocalLinesAmbiguous, Reason: "the indexed lines appear more than once in the local file"}
	}
	start := strings.Count(file[:pos], "\n") + 1
	return &store.LocalLines{Status: store.LocalLinesConfirmed, StartLine: start, EndLine: start + height - 1, SkipHeader: skip}
}

func unavailable(reason string) *store.LocalLines {
	return &store.LocalLines{Status: store.LocalLinesUnavailable, Reason: reason}
}
