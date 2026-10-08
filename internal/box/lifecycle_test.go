package box

import (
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
