package box

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/scope"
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
