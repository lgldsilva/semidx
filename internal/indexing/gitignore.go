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
	ignored, err := ignoredIn(projectPath, paths, false)
	if err != nil && !insideGitRepo(projectPath) {
		return nil, nil
	}
	return ignored, err
}

// GitIgnoredIn checks local reads against both repository and user exclusions.
// An error means even an empty result is inconclusive.
func GitIgnoredIn(dir string, paths []string) (map[string]bool, error) {
	return ignoredIn(dir, paths, true)
}

// ignoredIn is checkIgnore for a tree that may hold other repositories. Git
// refuses to judge the files of a submodule from outside, so only the submodule
// decides about them. A clone that merely sits in the tree obeys the outer rules
// and also its own, which git does not read from outside (.git/info/exclude).
func ignoredIn(dir string, paths []string, userExcludes bool) (map[string]bool, error) {
	var excludes string
	if userExcludes {
		var err error
		excludes, err = gitexec.ExcludesFile(context.Background(), dir)
		if err != nil {
			return nil, err
		}
	}
	ignored, err := checkIgnore(dir, paths, excludes)
	var links map[string]bool
	if errors.Is(err, errInSubmodule) {
		var linksErr error
		if links, linksErr = submodules(dir); linksErr != nil {
			return nil, linksErr
		}
		outer := outsideOf(links, paths)
		if len(outer) == len(paths) {
			return nil, err // git refused for a submodule it does not list: no progress
		}
		ignored, err = checkIgnore(dir, outer, excludes)
	}
	for repo, files := range byNestedRepo(dir, links, paths, ignored) {
		found, repoErr := ignoredIn(filepath.Join(dir, filepath.FromSlash(repo)), files, userExcludes)
		err = errors.Join(err, repoErr)
		for rel := range found {
			ignored[path.Join(repo, rel)] = true
		}
	}
	return ignored, err
}

// outsideOf returns the paths that are not inside one of the submodules.
func outsideOf(links map[string]bool, paths []string) []string {
	var out []string
	for _, p := range paths {
		if outermostParent(p, func(parent string) bool { return links[parent] }) == "" {
			out = append(out, p)
		}
	}
	return out
}

// byNestedRepo groups the paths not ignored yet by the outermost repository
// inside dir that holds them, relative to it. Paths of dir's own repository are
// left out.
func byNestedRepo(dir string, links map[string]bool, paths []string, ignored map[string]bool) map[string][]string {
	known := map[string]bool{}
	isRepo := func(parent string) bool {
		repo, seen := known[parent]
		if !seen {
			_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(parent), ".git"))
			repo = err == nil || links[parent]
			known[parent] = repo
		}
		return repo
	}
	out := map[string][]string{}
	for _, p := range paths {
		if ignored[p] {
			continue
		}
		if repo := outermostParent(p, isRepo); repo != "" {
			out[repo] = append(out[repo], strings.TrimPrefix(p, repo+"/"))
		}
	}
	return out
}

// outermostParent returns the shortest parent of the slash path p that matches,
// or "".
func outermostParent(p string, match func(parent string) bool) string {
	for i, c := range p {
		if c == '/' && match(p[:i]) {
			return p[:i]
		}
	}
	return ""
}

// submodules returns the paths under dir that its repository registers as
// submodules (gitlinks).
func submodules(dir string) (map[string]bool, error) {
	out, _, err := gitexec.RunStdin(context.Background(), dir, "", "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	links := map[string]bool{}
	for _, entry := range strings.Split(out, "\x00") {
		if meta, p, ok := strings.Cut(entry, "\t"); ok && strings.HasPrefix(meta, "160000 ") {
			links[p] = true
		}
	}
	return links, nil
}

// checkIgnore asks git, run in dir, which of the slash paths it ignores.
func checkIgnore(dir string, paths []string, excludes string) (map[string]bool, error) {
	args := []string{"check-ignore", "-z", "--stdin"}
	if excludes != "" {
		args = append([]string{"-c", "core.excludesFile=" + excludes}, args...)
	}
	out, warnings, err := gitexec.RunStdin(context.Background(), dir, strings.Join(paths, "\x00"), args...)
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
