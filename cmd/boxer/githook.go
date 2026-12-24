package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// githookCmd stands in for one of the repository's git hooks, called by the git an agent runs on the
// host. It is not in the usage: git calls it, through the directory box.GitHookEnv names.
func githookCmd(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || !slices.Contains(box.GitHooks, args[0]) {
		fmt.Fprintln(stderr, "usage: boxer githook <name> [args] (git calls this; run your hook with boxer run)")
		return 2
	}
	// git tells a hook which repository and index it runs for. boxer's own git calls find theirs.
	given := os.Environ()
	box.OwnGitHooks()
	for _, kv := range given {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") && !strings.HasPrefix(k, "GIT_CONFIG_") {
			_ = os.Unsetenv(k)
		}
	}
	e, err := box.Resolve("", os.Getenv("BOXER_HARNESS"), scope.Identity{SessionID: os.Getenv("BOXER_SESSION_ID"), AgentID: os.Getenv("BOXER_AGENT_ID")})
	var berr *box.Error
	if err != nil && errors.As(err, &berr) && berr.Cause == "NO_REPOSITORY" {
		return 0 // a bare repository: none of these hooks are its
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	argv, guest := e.GitHook(args[0], args[1:], given)
	switch {
	case argv == nil:
		return 0
	case !guest || vm.Inside():
		return hookOnHost(argv, given, stdin, stdout, stderr)
	}
	code, err := e.Run(argv, box.RunOpts{Stdin: stdin, Stdout: stdout, Stderr: stderr})
	if fallback := (*box.HostFallback)(nil); errors.As(err, &fallback) {
		fmt.Fprintln(stderr, err)
		e.Cfg.SandboxGit = false // the policy says to do without the sandbox
		argv, _ = e.GitHook(args[0], args[1:], given)
		return hookOnHost(argv, given, stdin, stdout, stderr)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return failCode(err)
	}
	if code != 0 {
		fmt.Fprintf(stderr, "boxer: this repository's %s hook ran in the sandbox and exited %d\n", args[0], code)
	}
	return code
}

// hookOnHost runs a hook where git would have, with the environment git gave it.
func hookOnHost(argv, given []string, stdin io.Reader, stdout, stderr io.Writer) int {
	for _, kv := range given {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") && !strings.HasPrefix(k, "GIT_CONFIG_KEY_") {
			_ = os.Setenv(k, v)
		}
	}
	return hostRun(argv, stdin, stdout, stderr)
}
