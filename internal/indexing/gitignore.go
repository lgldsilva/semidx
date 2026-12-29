package indexing

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/lgldsilva/semidx/internal/gitexec"
)

// errInSubmodule is git refusing to judge a path of a submodule from outside it.
var errInSubmodule = errors.New("path is in a submodule")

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
	ignored, err := checkIgnore(projectPath, paths)
	if errors.Is(err, errInSubmodule) {
		return checkIgnorePerRepo(projectPath, paths)
	}
	if err != nil && !insideGitRepo(projectPath) {
		return nil, nil
	}
	return ignored, err
}

// checkIgnore asks git, run in dir, which of the slash paths it ignores.
func checkIgnore(dir string, paths []string) (map[string]bool, error) {
	out, warnings, err := gitexec.RunStdin(context.Background(), dir,
		strings.Join(paths, "\x00"), "check-ignore", "-z", "--stdin")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 { // 1 = nothing is ignored
		err = nil
	}
	if err != nil && strings.Contains(warnings, "is in submodule") {
		return nil, errInSubmodule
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

// checkIgnorePerRepo asks each nested repository (submodule) about its own
// files, since the outer one refuses to.
func checkIgnorePerRepo(projectPath string, paths []string) (map[string]bool, error) {
	owners := map[string]string{".": "."} // directory -> nested repository root
	var ownerOf func(dir string) string
	ownerOf = func(dir string) string {
		owner, ok := owners[dir]
		if !ok {
			owner = dir
			if _, err := os.Lstat(filepath.Join(projectPath, filepath.FromSlash(dir), ".git")); err != nil {
				owner = ownerOf(path.Dir(dir))
			}
			owners[dir] = owner
		}
		return owner
	}
	byRepo := map[string][]string{}
	for _, p := range paths {
		repo := ownerOf(path.Dir(p))
		byRepo[repo] = append(byRepo[repo], strings.TrimPrefix(p, repo+"/"))
	}
	ignored := make(map[string]bool)
	var errs error
	for repo, files := range byRepo {
		found, err := checkIgnore(filepath.Join(projectPath, filepath.FromSlash(repo)), files)
		errs = errors.Join(errs, err)
		for rel := range found {
			if repo != "." {
				rel = repo + "/" + rel
			}
			ignored[rel] = true
		}
	}
	return ignored, errs
}

// insideGitRepo looks for a .git entry in dir and its parents without git's
// help, to tell a folder outside git from a repository git cannot use.
func insideGitRepo(dir string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return true
	}
	for {
		if _, err := os.Lstat(filepath.Join(abs, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return false
		}
		abs = parent
	}
}
