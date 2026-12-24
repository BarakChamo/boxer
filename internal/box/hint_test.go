package box

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func TestAFailureNamesWhatIsOnlyOnThisMachine(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	bin, tmp := t.TempDir(), filepath.Join(t.TempDir(), "notes.py")
	script(t, filepath.Join(bin, "onlyhere"), "#!/bin/sh\n", 0o755)
	script(t, tmp, "x", 0o644)
	script(t, filepath.Join(dir, "a.txt"), "x", 0o644)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for output, want := range map[string]string{
		"sh: 1: onlyhere: not found":                                                  "onlyhere is installed",
		"bash: line 1: onlyhere: command not found":                                   "onlyhere is installed",
		"sh: onlyhere: not found":                                                     "onlyhere is installed",
		"boxer: onlyhere: command not found in the sandbox":                           "onlyhere is installed",
		"sh: 1: nowhere-at-all: not found":                                            "",
		"python3: can't open file '" + tmp + "': [Errno 2] No such file or directory": tmp + " is on this machine",
		"cat: " + dir + "/a.txt: No such file or directory":                           "use /workspace/a.txt",
		"cat: /no/such/file: No such file or directory":                               "",
		"cat: /etc/hosts: No such file or directory":                                  "",
		"assertion failed at " + tmp:                                                  "",
	} {
		var b bytes.Buffer
		e.hintOnlyHere(&b, output)
		if got := b.String(); want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", output, got, want)
		}
	}
}
