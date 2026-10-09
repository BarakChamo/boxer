package config

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// keepHarnessRegistry puts the registered harness names back when the test ends. Registering one
// turns name checking on for every later test in the binary, and with -count=2 TestLayering's
// [harness.gemini-cli] was refused on the second pass.
func keepHarnessRegistry(t *testing.T) {
	names, aliases := slices.Clone(HarnessNames), maps.Clone(harnessAliases)
	t.Cleanup(func() { HarnessNames, harnessAliases = names, aliases })
}

func load(t *testing.T, body string) (Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "boxer.toml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return LoadFiles(p)
}

func TestNewKeysDefaultAndValidate(t *testing.T) {
	d := Defaults()
	if d.Restart != "on-failure" || d.IdleAction != "stop" {
		t.Fatalf("defaults: restart %q, idle_action %q", d.Restart, d.IdleAction)
	}
	for _, bad := range []string{
		`restart = "always"`,
		`idle_action = "pause"`,
		`volumes = ["pgdata"]`,
		`volumes = ["pg data:/x"]`,
		`volumes = ["pg:relative"]`,
		`volumes = ["pg:/a", "pg:/b"]`,
		"[network]\nallow_presets = [\"npmm\"]",
		"build = \"Dockerfile\"\nsmolfile = \"Smolfile\"",
		`user = "node; rm -rf /"`,
		`user = "a b"`,
		"[network]\nports = [\"70000:3000\"]",
		`mount_at = "workspace"`,
		`secrets = ["TOKEN=x"]`,
		"[env]\n\"A B\" = \"1\"",
		`packs_keep_last = -1`,
		`reclaim_every = "0s"`,
	} {
		if _, err := load(t, bad); err == nil {
			t.Errorf("%s must be refused", bad)
		}
	}
	for _, good := range []string{`volumes = ["pg-data_1:/var/lib/postgresql/data"]`, `user = "first.last"`, `user = "1000:1000"`, `user = "node:staff"`,
		`intercept_also = ["g++", "python3.12"]`, "[network]\nports = [\"127.0.0.1:8080:3000\", \"65535:3000/udp\"]"} {
		if _, err := load(t, good); err != nil {
			t.Fatal(err)
		}
	}
}

// intercept_also adds to the default list without restating it, and says nothing twice.
func TestInterceptAlsoExtendsTheDefault(t *testing.T) {
	c, err := load(t, `intercept_also = ["bundle", "npm", "rake"]`)
	if err != nil {
		t.Fatal(err)
	}
	got := c.Intercepted()
	if !slices.Equal(got[:len(Defaults().Intercept)], Defaults().Intercept) {
		t.Fatalf("the default list must be kept: %v", got)
	}
	if !slices.Contains(got, "bundle") || !slices.Contains(got, "rake") || len(got) != len(Defaults().Intercept)+2 {
		t.Fatalf("got %v", got)
	}
}

// A preset expands into its hosts beside allow_hosts, once each.
func TestAllowPresetsExpand(t *testing.T) {
	c, err := load(t, "[network]\nallow_hosts = [\"example.com\", \"pypi.org\"]\nallow_presets = [\"pypi\", \"npm\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"example.com", "pypi.org", "files.pythonhosted.org", "registry.npmjs.org"}
	if got := c.Network.AllowedHosts(); !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for name, hosts := range Presets {
		if len(hosts) == 0 {
			t.Errorf("preset %s is empty", name)
		}
	}
}

// What the 1.4 review found loading without complaint.
func TestReviewConfigFindings(t *testing.T) {
	for _, bad := range []string{
		"[netwrok]\nmode = \"on\"",
		"cpus = 0",
		`idle_timeout = "2 hours"`,
		`reclaim_every = "6"`,
		`ready_timeout = "x"`,
		"[prep]\ntarget = \"linux-arm64\"",
		"[cache]\nmanagers = [\"nmp\"]",
		"[network]\nports = [\"banana\"]",
	} {
		if _, err := load(t, bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	for _, good := range []string{`idle_timeout = "never"`, "[network]\nports = [\"auto:3000\", \"8080:3000\", \"127.0.0.1:9000:9000\", \"3000-3002:3000-3002\", \"5353:5353/udp\", \"[::1]:8080:80\"]", "[prep]\ntarget = \"linux/arm64/musl\"", "[futuretable]\nx = 1"} {
		if _, err := load(t, good); err != nil {
			t.Errorf("%q must load: %v", good, err)
		}
	}
	// An environment value that does not parse is an error, and one that is not a setting at all
	// (the guest's BOXER_URLS map) is ignored.
	t.Setenv("BOXER_CPUS", "four")
	if _, err := load(t, ""); err == nil || !strings.Contains(err.Error(), "BOXER_CPUS") {
		t.Errorf("BOXER_CPUS=four: %v", err)
	}
	t.Setenv("BOXER_CPUS", "2")
	t.Setenv("BOXER_URLS", "3000=https://web.app.localhost:1355")
	if c, err := load(t, "[urls]\nenabled = true"); err != nil || !c.URLs.Enabled {
		t.Errorf("the guest's BOXER_URLS map is not this setting: %v %v", c.URLs.Enabled, err)
	}
	t.Setenv("BOXER_NETWORK_MODE", "on")
	if c, _ := load(t, ""); c.Sources["network"] != "BOXER_NETWORK_MODE" {
		t.Errorf("doctor reads the source under the top-level key: %v", c.Sources)
	}
}

// A [harness.x] table in a later layer merges with the earlier one rather than replacing it.
func TestHarnessTablesMergeAcrossLayers(t *testing.T) {
	dir := t.TempDir()
	user, repo := filepath.Join(dir, "user.toml"), filepath.Join(dir, "repo.toml")
	os.WriteFile(user, []byte("[harness.claude]\nenforcement = \"hook\"\n"), 0o644)
	os.WriteFile(repo, []byte("[harness.claude]\nmode = \"tool\"\n"), 0o644)
	c, err := LoadFiles(user, repo)
	if err != nil {
		t.Fatal(err)
	}
	if h := c.Harness["claude"]; h.Mode != "tool" || h.Enforcement != "hook" {
		t.Fatalf("got %+v", h)
	}
}

// [harness.claude-code] configures `boxer shell claude` too, and a misspelt table is refused.
func TestHarnessTablesByEitherName(t *testing.T) {
	keepHarnessRegistry(t)
	RegisterHarnessAlias("claude", "claude-code") // what package inside registers
	c, err := load(t, "[harness.claude-code]\nmode = \"tool\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ForHarness("claude"); got.Mode != "tool" || c.Sources["mode"] == "harness.claude-code" {
		t.Fatalf("mode %q, and the caller's sources must be left alone: %q", got.Mode, c.Sources["mode"])
	}
	if _, err := load(t, "[harness.cladue-code]\nmode = \"tool\"\n"); err == nil {
		t.Fatal("a misspelt harness table must be refused")
	}
}

// A name that is not a program is dropped with a warning rather than refused: refusing failed
// every command in a repository whose file had worked before.
func TestBadProgramNamesAreDroppedNotRefused(t *testing.T) {
	c, err := load(t, "intercept_also = [\"npm i\", \"x\\nrm\", \"rails\", \"bin/rake\"]\npassthrough = [\"*\"]\n[env]\n\"npm_config_@org:registry\" = \"https://x\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.InterceptAlso, ",") != "rails" || len(c.Warnings) != 3 {
		t.Fatalf("kept %v, warned %v", c.InterceptAlso, c.Warnings)
	}
}

// intercept = ["*"] keeps meaning everything even when intercept_also adds names: the wildcard was
// only recognised as the exact list ["*"], so adding a name let unlisted programs run on the host.
func TestWildcardInterceptSurvivesInterceptAlso(t *testing.T) {
	c, err := load(t, "intercept = [\"*\"]\nintercept_also = [\"rails\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Intercepted(); len(got) != 1 || got[0] != "*" {
		t.Fatalf("want the wildcard, got %v", got)
	}
}

// What the pre-launch review found loading without complaint: a unit read from its letters as a
// set, durations that silently meant something else, mount paths that reach the guest's shell or
// cover its root, and port forwards the backend would refuse only when the sandbox starts.
func TestPrelaunchConfigFindings(t *testing.T) {
	for _, bad := range []string{
		`memory = "4BIG"`,
		`memory = "4GG"`,
		`memory = "4K"`,
		`idle_timeout = "-1h"`,
		`ready_timeout = "-5s"`,
		`ready_timeout = "0s"`,
		`mount_at = "/"`,
		`mount_at = "/../etc"`,
		`mount_at = "/a:/b"`,
		`mount_at = "/w s;id"`,
		`mount_at = "/workspace/"`,
		"[network]\nports = [\"127.0.0.1:0:3000\"]",
		"[network]\nports = [\"127.0.0.1:8080:0\"]",
		"[network]\nports = [\"999.0.0.1:8080:3000\"]",
		"[network]\nports = [\"8080:3000\", \"8080:4000\"]",
		"[network]\nports = [\"8000-8010:8000-8010\", \"8005:3000\"]",
		"[network]\nports = [\"8010-8000:8010-8000\"]",
	} {
		if _, err := load(t, bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	for _, good := range []string{
		`memory = "4GiB"`, `memory = "512mb"`, `memory = "2048"`,
		`idle_timeout = "0s"`, `mount_at = "/src/my-app.v2"`,
		"[network]\nports = [\"[::0]:8080:3000\", \"8080:3000/udp\", \"127.0.0.2:8080:3000\", \"8080:3000\"]",
	} {
		if _, err := load(t, good); err != nil {
			t.Errorf("%q must load: %v", good, err)
		}
	}
	if mib, _ := MemoryMiB("4GiB"); mib != 4096 {
		t.Errorf("4GiB = %d MiB", mib)
	}
}

// Found by the fifth pre-launch round: each loaded and failed later, or did something else.
func TestRoundFiveConfigFindings(t *testing.T) {
	for _, bad := range []string{
		"[network]\nports = [\"8000-8002:9000-9001\"]",
		"[network]\nports = [\"8000-8002:9000\"]",
		"[network]\nports = [\"8000:9000-9001\"]",
		"[network]\nports = [\"0.0.0.0:8080:80\", \"8080:81\"]",
		"[network]\nports = [\"127.0.0.1:8080:80\", \"0.0.0.0:8080:81\"]",
		"[network]\nports = [\"[::]:8080:80\", \"[::1]:8080:81\"]",
		`memory = "4 G"`,
		`cpus = 1025`,
		"[tasks.t]\ncmd = \"x\"\nenv = { \"A=B\" = \"1\" }",
		"[prep]\ntarget = \"linux//musl\"",
		"[prep]\ntarget = \"linux/arm64/\"",
		"[urls]\nname = \"../../x\"",
		"[urls]\nname = \"a.b\"",
	} {
		_, err := load(t, bad)
		var ce *Error
		if !errors.As(err, &ce) || !strings.Contains(err.Error(), "boxer.toml: ") || !strings.Contains(err.Error(), "fix:") {
			t.Errorf("%q must be refused naming the file, with a fix: %v", bad, err)
		}
	}
	for _, good := range []string{
		"[network]\nports = [\"8000-8002:9000-9002\", \"0.0.0.0:8080:80\", \"[::1]:8080:81\", \"9090:90\", \"0.0.0.0:9090:90/udp\"]",
		`cpus = 1024`,
		"[tasks.t]\ncmd = \"x\"\nenv = { A = \"B=C\" }",
		"[prep]\ntarget = \"linux/x86_64/gnu\"",
		"[urls]\nname = \"My-shop2\"",
	} {
		if _, err := load(t, good); err != nil {
			t.Errorf("%q must load: %v", good, err)
		}
	}
	// An empty variable is unset, not a backend named "".
	t.Setenv("BOXER_BACKEND", "")
	t.Setenv("BOXER_CPUS", "")
	if c, err := load(t, ""); err != nil || c.Backend != Defaults().Backend || c.CPUs != Defaults().CPUs {
		t.Errorf("empty BOXER_* must read as unset: %v %q %d", err, c.Backend, c.CPUs)
	}
}

// A refusal names the file and the key and says what to do next, on the `boxer:` line every
// other refusal uses, so an agent can act on it without opening the file to find out.
func TestConfigErrorNamesFileKeyAndFix(t *testing.T) {
	p := filepath.Join(t.TempDir(), "boxer.toml")
	os.WriteFile(p, []byte(`memory = "4BIG"`), 0o644)
	_, err := LoadFiles(p)
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("want a *config.Error, got %T %v", err, err)
	}
	for _, want := range []string{"boxer: " + p + ": memory", "CONFIG_INVALID", "fix:       correct memory in " + p} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%s", want, err)
		}
	}
	t.Setenv("BOXER_MEMORY", "4BIG")
	if _, err := load(t, ""); err == nil || !strings.Contains(err.Error(), "BOXER_MEMORY: memory") || !strings.Contains(err.Error(), "unset BOXER_MEMORY") {
		t.Errorf("an environment value must be named as one: %v", err)
	}
}

// allow_hosts is valid under every mode, but under "on" it holds nothing back; saying so is the
// difference between an allowlist and the belief in one.
func TestAllowHostsUnderOpenNetworkWarns(t *testing.T) {
	c, err := load(t, "backend = \"docker\"\n[network]\nmode = \"on\"\nallow_hosts = [\"example.com\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(c.Warnings, "\n"), "allow_hosts has no effect") {
		t.Errorf("warnings: %v", c.Warnings)
	}
}
