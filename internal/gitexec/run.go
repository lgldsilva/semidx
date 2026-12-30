// Package gitexec provides a safe, hermetic git runner shared by gitmeta
// (identity resolution) and repotools (worktree/branch/status tools).
// The security checks and env cleansing must not be duplicated — use this
// package whenever semidx needs to execute a git subcommand.
package gitexec

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/lgldsilva/semidx/internal/gitenv"
)

// Run executes a git subcommand in dir with hermetic config (no global/system
// config, so tests and odd environments behave predictably) and returns trimmed
// stdout. It rejects unsafe directories (containing "..", starting with "-" or
// "~") to prevent path-traversal / injection.
func Run(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := run(ctx, dir, nil, nil, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// RunStdin executes a git subcommand like Run, feeding input to the process's
// standard input, for subcommands that read paths from stdin (e.g.
// "check-ignore -z --stdin"). Unlike Run it returns raw stdout — NUL-separated
// payloads must not be whitespace-trimmed — plus what git wrote to stderr, in
// the C locale: git can succeed while warning that its answer is incomplete.
func RunStdin(ctx context.Context, dir, input string, args ...string) (stdout, stderr string, err error) {
	var buf strings.Builder
	stdout, err = run(ctx, dir, strings.NewReader(input), &buf, args...)
	return stdout, buf.String(), err
}

// ExcludesFile reads just the effective path in this repository's context,
// including conditional includes and local overrides. Only this config query
// sees global/system settings. An absent key uses Git's default ignore file.
func ExcludesFile(ctx context.Context, dir string) (string, error) {
	cmd, err := command(ctx, dir, "config", "--null", "--path", "--default", "", "--get", "core.excludesFile")
	if err != nil {
		return "", err
	}
	// GIT_CONFIG redirects only "git config", not "git check-ignore".
	cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "GIT_CONFIG=") })
	var warnings strings.Builder
	cmd.Stderr = &warnings
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	path, ok := strings.CutSuffix(string(out), "\x00")
	if !ok || warnings.Len() != 0 {
		return "", fmt.Errorf("could not determine Git exclusions")
	}
	return path, nil
}

func command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	if strings.Contains(dir, "..") || strings.HasPrefix(dir, "-") || strings.HasPrefix(dir, "~") {
		return nil, fmt.Errorf("unsafe git directory: %q", dir)
	}
	fullArgs := append([]string{"git", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = fullArgs
	// Never let repository locations inherited from a hook override -C.
	cmd.Env = gitenv.Clean(cmd.Environ())
	return cmd, nil
}

func run(ctx context.Context, dir string, stdin io.Reader, stderr *strings.Builder, args ...string) (string, error) {
	cmd, err := command(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	cmd.Stdin = stdin
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	if stderr != nil { // else Output keeps it in the ExitError
		cmd.Stderr = stderr
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}
