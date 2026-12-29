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
	ignored, err := ignoredIn(projectPath, paths)
	if err != nil && !insideGitRepo(projectPath) {
		return nil, nil
	}
	return ignored, err
}

// ignoredIn is checkIgnore for a tree that may hold submodules: git refuses to
// judge their files from outside, so each one decides about its own.
func ignoredIn(dir string, paths []string) (map[string]bool, error) {
	ignored, err := checkIgnore(dir, paths)
	if !errors.Is(err, errInSubmodule) {
		return ignored, err
	}
	links, linksErr := submodules(dir)
	if linksErr != nil {
		return nil, linksErr
	}
	byRepo := map[string][]string{}
	for _, p := range paths {
		repo := "."
		for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
			if links[parent] {
				repo = parent
				break
			}
		}
		byRepo[repo] = append(byRepo[repo], strings.TrimPrefix(p, repo+"/"))
	}
	if len(byRepo["."]) == len(paths) {
		return nil, err // git refused for a submodule it does not list: no progress
	}
	ignored = make(map[string]bool)
	var errs error
	for repo, files := range byRepo {
		found, err := ignoredIn(filepath.Join(dir, filepath.FromSlash(repo)), files)
		errs = errors.Join(errs, err)
		for rel := range found {
			ignored[path.Join(repo, rel)] = true
		}
	}
	return ignored, errs
}

// submodules returns the paths under dir that its repository registers as
// submodules (gitlinks). A clone that merely sits in the tree is not one: the
// outer repository's rules apply to it.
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
