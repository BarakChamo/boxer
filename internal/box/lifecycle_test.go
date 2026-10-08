package box

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func lifecycleEnv(t *testing.T, toml string) (*Env, string) {
	t.Helper()
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+toml)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	return e, log
}

// A recreate whose new image cannot be had keeps the sandbox it has. It used to delete it first,
// and the create after the delete failed with nothing in its place.
func TestARecreateKeepsTheSandboxWhenTheImageCannotBeHad(t *testing.T) {
	e, log := lifecycleEnv(t, "image = \"alpine\"\n")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	e.Cfg.Image = "fail-image" // the fake cannot pull or pack this one
	_, err := e.Ensure(true, true)
	var be *Error
	if !errors.As(err, &be) || be.Cause != "CREATE_FAILED" || !strings.Contains(be.Reason, "fail-image") || !strings.Contains(be.Fix, "--recreate") {
		t.Fatalf("want a refusal naming the image, got %v", err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "machine delete") {
		t.Fatalf("the working sandbox was deleted for an image that cannot be had:\n%s", b)
	}
	if _, ok, _ := e.Exists(); !ok {
		t.Fatal("the sandbox is gone")
	}
}

// Interrupting setup stops it in the guest and is an interruption, not SETUP_FAILED, and nothing
// records the setup as done or failed, so the next command runs it again.
func TestAnInterruptedSetupRunsAgainOnTheNextCommand(t *testing.T) {
	flags := t.TempDir()
	first, again := filepath.Join(flags, "first"), filepath.Join(flags, "again")
	// The fake runs the line in place of smolvm, so its parent is this process: the TERM it sends
	// is the one a person would. The second time it just records that it ran.
	line := "if [ -f " + first + " ]; then touch " + again + "; else touch " + first + "; kill -TERM $PPID; exec sleep 5; fi"
	e, log := lifecycleEnv(t, "setup = [\""+strings.ReplaceAll(line, `"`, `\"`)+"\"]\n")
	_, err := e.Ensure(true, false)
	var be *Error
	var intr *vm.Interrupted
	if !errors.As(err, &be) || be.Cause != "INTERRUPTED" || !errors.As(err, &intr) || intr.Signal != syscall.SIGTERM {
		t.Fatalf("want an interruption, got %v", err)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "boxer-stop BOXER_RUN=") {
		t.Fatalf("the setup was not stopped in the guest:\n%s", b)
	}
	if _, err := e.Ensure(true, false); err != nil { // what the next `run` does
		t.Fatal(err)
	}
	if _, err := os.Stat(again); err != nil {
		t.Fatal("the interrupted setup did not run again on the next command")
	}
}

// up does not report a sandbox up whose last `ready` failed: it waits for ready again. run does
// not, so a service that never comes up does not hold every command for ready_timeout.
func TestUpWaitsForReadyAgainAfterNotReady(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "ready")
	e, log := lifecycleEnv(t, "ready = \"test -f "+flag+"\"\nready_timeout = \"200ms\"\n")
	var be *Error
	if _, err := e.Ensure(true, false); !errors.As(err, &be) || be.Cause != "NOT_READY" {
		t.Fatalf("want NOT_READY, got %v", err)
	}
	before, _ := os.ReadFile(log)
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatalf("run must not wait for ready again: %v", err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b[len(before):]), "test -f "+flag) {
		t.Fatal("run probed ready again")
	}
	e.RetryFailedSetup() // what `up` does
	if _, err := e.Ensure(true, false); !errors.As(err, &be) || be.Cause != "NOT_READY" {
		t.Fatalf("up reported a sandbox up whose ready still fails: %v", err)
	}
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if provisioned(e.Scope.Key) != "ok" {
		t.Fatalf("provisioned %q once ready passed", provisioned(e.Scope.Key))
	}
}

// A `start` list changed under a running sandbox launches nothing until a restart, and says so
// until one has.
func TestAChangedStartListNamesRestart(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	e.Stderr = &out
	e.Cfg.Start = []string{"echo serving"}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "`start` list changed") || !strings.Contains(out.String(), "fix: boxer restart") {
		t.Fatalf("no hint that start changed: %q", out.String())
	}
	if err := e.RestartServices(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("still warning after the restart: %q", out.String())
	}
}

// The egress fix on a failed run includes the recreate the allowlist needs, as setup's does.
func TestTheRunEgressFixNamesTheRecreate(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	vmtest.SetEgress(t, `[{"timestamp":"2099-01-01T00:00:00Z","operation":"resolve","dest":"registry.npmjs.org"}]`)
	var errb bytes.Buffer
	if _, err := e.Run([]string{"false"}, RunOpts{Stdin: strings.NewReader(""), Stderr: &errb}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errb.String(), `fix: add "registry.npmjs.org" to network.allow_hosts in boxer.toml, then: boxer up --recreate`) {
		t.Fatalf("stderr: %s", errb.String())
	}
}

// A program smolvm cannot find is one line, boxer's, not smolvm's raw one and then boxer's.
// Stderr is held back only while it could be smolvm's line: anything else, a prompt with no
// newline included, passes the moment it arrives.
func TestAMissingProgramIsOneLine(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghostprog"), []byte("#!/bin/sh\necho 'executable file `ghostprog` not found in $PATH: No such file or directory' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e, _ := lifecycleEnv(t, "")
	var out, errb bytes.Buffer
	code, err := e.Run([]string{"ghostprog"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb})
	if err != nil || code != 127 || errb.String() != "boxer: ghostprog: command not found in the sandbox\n" {
		t.Fatalf("%d %v %q", code, err, errb.String())
	}
	errb.Reset()
	mine := "echo 'executable file `x` is mine' >&2; echo more >&2; exit 3"
	if code, _ := e.Run([]string{"sh", "-c", mine}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb}); code != 3 ||
		errb.String() != "executable file `x` is mine\nmore\n" {
		t.Fatalf("a program's own stderr was changed: %d %q", code, errb.String())
	}
	var w bytes.Buffer
	n := &notFoundLine{w: &w}
	if _, _ = n.Write([]byte("Password: ")); w.String() != "Password: " {
		t.Fatalf("a prompt was held back: %q", w.String())
	}
}
