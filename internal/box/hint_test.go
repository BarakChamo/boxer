package box

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/config"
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
	script(t, filepath.Join(bin, "boxer"), "#!/bin/sh\n", 0o755)
	script(t, tmp, "x", 0o644)
	script(t, filepath.Join(dir, "a.txt"), "x", 0o644)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for output, want := range map[string]string{
		"sh: 1: onlyhere: not found":                                                  "onlyhere is installed",
		"bash: line 1: onlyhere: command not found":                                   "onlyhere is installed",
		"sh: onlyhere: not found":                                                     "onlyhere is installed",
		"boxer: onlyhere: command not found in the sandbox":                           "onlyhere is installed",
		"sh: 1: boxer: not found":                                                     "run the boxer command on its own; for a server the sandbox runs, use http://127.0.0.1:<its port>",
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

// In a fresh clone the repository's settings are held back, and the hints told the reader to add to
// boxer.toml what it already says. The fix there is the approval.
func TestAHintForAHeldBackSettingAsksForTrust(t *testing.T) {
	e, _ := lifecycleEnv(t, "passthrough = [\"git\", \"onlyhere\"]\n[network]\nallow_hosts = [\"registry.npmjs.org\", \"10.1.0.0/16\"]\n")
	bin := t.TempDir()
	script(t, filepath.Join(bin, "onlyhere"), "#!/bin/sh\n", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("BOXER_TRUST", "")
	e, err := Resolve(e.Scope.Root, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = &bytes.Buffer{}
	const trust, edit = "boxer trust --repo", "in boxer.toml, ask"
	for _, c := range []struct{ line, want, not string }{
		{refusedLine("registry.npmjs.org"), trust + ", then: boxer up --recreate", edit},
		{refusedLine("10.1.2.3"), trust + ", then: boxer up --recreate", edit},
		{refusedLine("elsewhere.example.com"), `add "elsewhere.example.com" to network.allow_hosts in boxer.toml, ask`, trust},
		{"echo 'sh: 1: onlyhere: not found' >&2; exit 127", trust, "image_setup"},
	} {
		var errb bytes.Buffer
		if _, err := e.Run([]string{"sh", "-c", c.line}, RunOpts{Stdin: strings.NewReader(""), Stderr: &errb}); err != nil {
			t.Fatal(err)
		}
		if got := errb.String(); !strings.Contains(got, c.want) || strings.Contains(got, c.not) {
			t.Errorf("%s:\n got %q\nwant %q and not %q", c.line, got, c.want, c.not)
		}
	}
}

func refusedLine(host string) string {
	return `sleep 0.5; echo '[{"timestamp":"2099-01-01T00:00:00Z","operation":"resolve","dest":"` + host + `"}]' > "$FAKE_STATE.egress"; exit 1`
}

// `boxer url` prints the address this machine uses; in the sandbox, where the agent's curl runs,
// nothing answers there, and the failure said nothing about it.
func TestAFailedCommandOnTheHostsPortIsToldTheGuests(t *testing.T) {
	e, _ := lifecycleEnv(t, "[network]\nports = [\"auto:3000\"]\n")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	m, _, err := e.Exists()
	if err != nil {
		t.Fatal(err)
	}
	host := PortsOf(m)["3000"]
	for line, want := range map[string]bool{
		"exit 7 # curl -s http://127.0.0.1:" + host + "/":                                          true,
		"echo 'curl: (7) Failed to connect to localhost port " + host + " after 0 ms' >&2; exit 7": true,
		"exit 7 # curl -s http://127.0.0.1:3000/":                                                  false,
		"exit 0 # curl -s http://127.0.0.1:" + host + "/":                                          false,
	} {
		var errb bytes.Buffer
		if _, err := e.Run([]string{"sh", "-c", line}, RunOpts{Stdin: strings.NewReader(""), Stderr: &errb}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(errb.String(), "fix: use http://127.0.0.1:3000 in a command that runs in the sandbox"); got != want {
			t.Errorf("%s: hint %v, want %v: %q", line, got, want, errb.String())
		}
	}
}

// The brief sent the agent's own curl to an address that does not answer from the sandbox.
func TestTheBriefNamesBothAddressesOfAServer(t *testing.T) {
	cfg := config.Defaults()
	cfg.Network.Ports = []string{"auto:3000"}
	for _, urls := range []bool{false, true} {
		cfg.URLs.Enabled = urls
		if n := DevServerNote(cfg); !strings.Contains(n, "A command in the sandbox (a curl, a test) reaches it at http://127.0.0.1:<its port>") || !strings.Contains(n, "`boxer url`") {
			t.Errorf("urls %v: %s", urls, n)
		}
	}
}
