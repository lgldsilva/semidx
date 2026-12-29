package indexing

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lgldsilva/semidx/internal/gitexec"
)

// gitIgnoredPaths returns the set of slash-separated relative paths that git
// ignores in projectPath (.gitignore files, .git/info/exclude). Outside a git
// repository no rule applies: nil, nil. An error means the rules could not be
// fully applied (git failed, or could not read an ignore file); the paths
// returned with it are git's best answer, not proof.
func gitIgnoredPaths(projectPath string, relPaths []string) (map[string]bool, error) {
	if len(relPaths) == 0 {
		return nil, nil
	}
	paths := make([]string, len(relPaths))
	for i, rel := range relPaths {
		paths[i] = filepath.ToSlash(rel)
	}
	out, warnings, err := gitexec.RunStdin(context.Background(), projectPath,
		strings.Join(paths, "\x00"), "check-ignore", "-z", "--stdin")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 { // 1 = nothing is ignored
		err = nil
	}
	if strings.Contains(warnings, "not a git repository") {
		return nil, nil
	}
	if first, _, _ := strings.Cut(strings.TrimSpace(warnings), "\n"); first != "" {
		err = errors.Join(err, errors.New(first))
	}
	ignored := make(map[string]bool)
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			ignored[p] = true
		}
	}
	return ignored, err
}
