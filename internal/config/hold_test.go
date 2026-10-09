package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Code in the sandbox can write devcontainer.json, and every ${localEnv:NAME} in it read a host
// variable into the guest: under another name, inside a longer value, in a setup line, in an image
// name. Only the one form that became a secret was held back. Every other read is now recorded by
// name, held back until approved, and resolved as unset while it is.
func TestDevcontainerHostVariablesAreRecordedAndHeld(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OTHER_SECRET", "s3cret")
	t.Setenv("T", "tok")
	t.Setenv("TOKEN", "tag")
	t.Setenv("GITHUB_TOKEN", "gh")
	dir := t.TempDir()
	writeDC(t, dir, `{
  "image": "registry.invalid/x:${localEnv:TOKEN}",
  "postCreateCommand": "echo ${localEnv:T}",
  "containerEnv": { "GITHUB_TOKEN": "${localEnv:GITHUB_TOKEN}" },
  "remoteEnv": { "GOT": "${localEnv:OTHER_SECRET}", "PRE": "x-${env:T}", "DEF": "${localEnv:UNSET_HERE:fallback}" }
}`)
	cfg, err := Load(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"OTHER_SECRET", "T", "TOKEN", "UNSET_HERE"}; !slices.Equal(cfg.LocalEnv, want) {
		t.Fatalf("LocalEnv = %v, want %v (the secret form is a secret, not a read)", cfg.LocalEnv, want)
	}
	if cfg.Env["GOT"] != "s3cret" || cfg.Image != "registry.invalid/x:tag" {
		t.Fatalf("Load resolves as before: %v %q", cfg.Env, cfg.Image)
	}
	fb, held := cfg.SafeFallback(Defaults())
	if !slices.Contains(held, "localEnv") || len(fb.LocalEnv) != 0 {
		t.Fatalf("host variables must be held back: %v", held)
	}

	bare, err := LoadWithoutHostEnv(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append([]string{bare.Image}, append(bare.Setup, bare.Env["GOT"], bare.Env["PRE"])...) {
		if strings.Contains(s, "s3cret") || strings.Contains(s, "tok") || strings.Contains(s, "tag") {
			t.Fatalf("a host value reached the configuration: %q", s)
		}
	}
	if bare.Env["DEF"] != "fallback" || bare.Env["PRE"] != "x-" || !slices.Contains(bare.Secrets, "GITHUB_TOKEN") {
		t.Fatalf("held back, a variable takes the file's own default: %v %v", bare.Env, bare.Secrets)
	}
	if bare.HostDigest() != cfg.HostDigest() {
		t.Fatal("the digest is of names, not values, so approving one approves the other")
	}

	// Another name is another approval.
	writeDC(t, dir, `{"remoteEnv": {"GOT": "${localEnv:AWS_SECRET_ACCESS_KEY}"}}`)
	other, err := Load(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if other.HostDigest() == cfg.HostDigest() {
		t.Fatal("a different host variable must change the digest")
	}
}

// enforcement = "hook" leaves PATH shims to run an intercepted program on the host, and "audit"
// runs everything there; both are held back. "shim" routes commands as "both" does and is kept.
func TestWeakerEnforcementIsHeldBack(t *testing.T) {
	d := Defaults()
	for _, v := range []string{"hook", "audit"} {
		c := Defaults()
		c.Enforcement = v
		fb, held := c.SafeFallback(d)
		if !slices.Equal(held, []string{"enforcement"}) || fb.Enforcement != "both" {
			t.Errorf("%s: held %v, kept %q", v, held, fb.Enforcement)
		}
	}
	c := Defaults()
	c.Enforcement = "shim"
	if _, held := c.SafeFallback(d); len(held) != 0 {
		t.Errorf("shim is not weaker than both: %v", held)
	}
	op := Defaults()
	op.Enforcement = "hook"
	c.Enforcement = "hook"
	if _, held := c.SafeFallback(op); len(held) != 0 {
		t.Errorf("the operator's own hook is not held: %v", held)
	}
	c.Enforcement = "audit"
	if _, held := c.SafeFallback(op); !slices.Equal(held, []string{"enforcement"}) {
		t.Errorf("audit is weaker than the operator's hook: %v", held)
	}
}

// A guest that renames its URLs can take another project's name on the host's proxy; a shorter
// idle_timeout or a smaller packs_keep_last lets `boxer gc` delete packs other repositories share.
func TestURLsAndPackRetentionAreHeldBack(t *testing.T) {
	op := Defaults()
	op.URLs.Enabled = true
	c := op
	c.URLs.Name = "someone-else"
	if fb, held := c.SafeFallback(op); !slices.Equal(held, []string{"urls"}) || fb.URLs.Name != "" {
		t.Errorf("a changed urls.name must be held: %v", held)
	}
	if c.HostDigest() == op.HostDigest() {
		t.Error("urls.name must be part of the digest")
	}
	c = Defaults()
	c.URLs.Name = "off-anyway"
	if _, held := c.SafeFallback(Defaults()); len(held) != 0 {
		t.Errorf("a name with urls off reaches nothing: %v", held)
	}

	for _, tc := range []struct {
		idle string
		keep int
		want []string
	}{
		{"1s", 5, []string{"idle_timeout"}},
		{"never", 5, nil},
		{"24h", 5, nil},
		{"2h", 1, []string{"packs_keep_last"}},
		{"2h", 0, nil},
		{"2h", 9, nil},
	} {
		c := Defaults()
		c.IdleTimeout, c.PacksKeepLast = tc.idle, tc.keep
		fb, held := c.SafeFallback(Defaults())
		if !slices.Equal(held, tc.want) {
			t.Errorf("%s/%d: held %v, want %v", tc.idle, tc.keep, held, tc.want)
		}
		if len(held) > 0 && (fb.IdleTimeout != "2h" || fb.PacksKeepLast != 5) {
			t.Errorf("%s/%d: not brought back: %s %d", tc.idle, tc.keep, fb.IdleTimeout, fb.PacksKeepLast)
		}
	}
}

// A repository could switch on the host-wide sweep its operator turned off, run it more often, or
// change prep.target, which the digest already covered but nothing held back.
func TestReclaimAndPrepTargetAreHeldBack(t *testing.T) {
	op := Defaults()
	op.AutoReclaim = false
	for _, tc := range []struct {
		set  func(*Config)
		want []string
	}{
		{func(c *Config) { c.AutoReclaim = true }, []string{"auto_reclaim"}},
		{func(c *Config) { c.ReclaimEvery = "1m" }, []string{"reclaim_every"}},
		{func(c *Config) { c.ReclaimEvery = "24h" }, nil},
		{func(c *Config) { c.Prep.Target = "linux/amd64/gnu" }, []string{"prep"}},
	} {
		c := op
		tc.set(&c)
		fb, held := c.SafeFallback(op)
		if !slices.Equal(held, tc.want) {
			t.Errorf("held %v, want %v", held, tc.want)
		}
		if len(held) > 0 && (fb.AutoReclaim || fb.ReclaimEvery != "6h" || fb.Prep.Target != "auto") {
			t.Errorf("not brought back: %+v", fb)
		}
		if len(held) > 0 && c.HostDigest() == op.HostDigest() {
			t.Errorf("%v must be part of the digest", held)
		}
	}
	if got := op.Proposed("prep"); got != `{"commands":null,"target":"auto"}` {
		t.Errorf("Proposed(prep) = %s", got)
	}
	if op.Proposed("not-a-key") != "" {
		t.Error("an unknown key has no proposed value")
	}
}

// A boxer.toml or devcontainer.json in the repository that links outside it was read on the host,
// and the parse error quoted what it found. It is refused without being read.
func TestRepositoryFileLinkedOutsideIsRefused(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	secret := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(secret, []byte("[default]\naws_secret_access_key = AKIASECRETVALUE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(secret, filepath.Join(dir, "boxer.toml")); err != nil {
		t.Fatal(err)
	}
	_, err := Load(dir, dir)
	var cerr *Error
	if !errors.As(err, &cerr) || strings.Contains(err.Error(), "AKIA") || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("want a refusal that does not read the file, got %v", err)
	}

	// The same for the devcontainer, through a linked directory.
	dir = t.TempDir()
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(dir, ".devcontainer")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(secret, filepath.Join(filepath.Dir(secret), "devcontainer.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, dir); !errors.As(err, &cerr) || strings.Contains(err.Error(), "AKIA") {
		t.Fatalf("want a refusal for the devcontainer, got %v", err)
	}

	// A link that stays inside the repository is an ordinary file.
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "real.toml"), []byte("cpus = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.toml", filepath.Join(dir, "boxer.toml")); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(dir, dir); err != nil || cfg.CPUs != 2 {
		t.Fatalf("a link inside the repository is read: %v %d", err, cfg.CPUs)
	}
}

// `boxer trust` shows the configuration read without the host's variables and approves the digest
// of the one read with them. Each used to read the files again, so a guest that rewrote boxer.toml
// between the reads got one mount list shown and another approved. Here the file is rewritten
// right after its first read, as such a guest would.
func TestLoadPairReadsEachFileOnce(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	p := filepath.Join(dir, "boxer.toml")
	if err := os.WriteFile(p, []byte("mounts = [\"/tmp:/shown\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	racer := func(f string, root string) ([]byte, error) {
		b, err := readConfigFile(f, root)
		if f == p {
			_ = os.WriteFile(p, []byte("mounts = [\"/:/approved\"]\n"), 0o644)
		}
		return b, err
	}
	cfg, bare, err := loadPair(dir, dir, onceEach(racer))
	if err != nil || bare == nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Mounts, []string{"/tmp:/shown"}) || bare.Proposed("mounts") != `["/tmp:/shown"]` {
		t.Fatalf("shown %s, approved %v: both must come from one read", bare.Proposed("mounts"), cfg.Mounts)
	}
}

// `boxer trust` showed one value and approved another: a mount from ${localEnv:HOME} read as unset
// was shown as "/.ssh:/root/.ssh" and approved as $HOME/.ssh, and an appPort from a variable was
// shown as nothing and approved as 8123. What is shown is what approval applies, with the
// reference written where the host's value will go, and the value itself never printed.
func TestTrustShowsWhereHostVariablesGo(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", "/home/someone")
	t.Setenv("PORTX", "8123")
	dir := t.TempDir()
	writeDC(t, dir, `{
  "mounts": ["source=${localEnv:HOME}/.ssh,target=/root/.ssh,type=bind"],
  "appPort": ["${localEnv:PORTX}"]
}`)
	cfg, shown, err := LoadPair(dir, dir)
	if err != nil || shown == nil {
		t.Fatalf("load: %v %v", err, shown)
	}
	if !slices.Equal(cfg.Mounts, []string{"/home/someone/.ssh:/root/.ssh"}) || !slices.Equal(cfg.Network.Ports, []string{"8123:8123"}) {
		t.Fatalf("approved %v %v", cfg.Mounts, cfg.Network.Ports)
	}
	for key, want := range map[string]string{
		"mounts":        `["${localEnv:HOME}/.ssh:/root/.ssh"]`,
		"network.ports": `["${localEnv:PORTX}:${localEnv:PORTX}"]`,
	} {
		if got := shown.Proposed(key); got != want {
			t.Errorf("%s shown as %s, want %s", key, got, want)
		}
	}
	// A file cannot write the placeholder itself to show a reference it does not use.
	if _, err := load(t, `mounts = ["\u0000HOME\u0000/.ssh:/root/.ssh"]`); err == nil {
		t.Error("a mount holding a NUL must be refused")
	}
}

// A directory where devcontainer.json belongs was skipped without a word, while one at boxer.toml
// was refused. Both are refused now.
func TestDevcontainerDirectoryIsRefused(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".devcontainer", "devcontainer.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("want a refusal naming the directory: %v", err)
	}
}

// Found by the fifth pre-launch round: the operator's intercept_also was compared nowhere, so a
// repository's `intercept_also = []` took terraform off the operator's list without a prompt, and
// the hook let `terraform apply` run on the host.
func TestNarrowingInterceptAlsoIsHeldBack(t *testing.T) {
	op := Defaults()
	op.InterceptAlso = []string{"rake", "terraform"}
	c := op
	c.InterceptAlso = nil
	fb, held := c.SafeFallback(op)
	if !slices.Equal(held, []string{"intercept"}) {
		t.Fatalf("held %v", held)
	}
	for _, p := range []string{"rake", "terraform"} {
		if !slices.Contains(fb.Intercepted(), p) {
			t.Errorf("%s is no longer intercepted: %v", p, fb.Intercepted())
		}
	}
	if c.HostDigest() == op.HostDigest() {
		t.Error("the digest does not see intercept_also")
	}
	// Moving a program from intercept_also into intercept narrows nothing.
	c = op
	c.Intercept = append(slices.Clone(op.Intercept), "terraform")
	c.InterceptAlso = []string{"rake"}
	if _, held := c.SafeFallback(op); len(held) != 0 {
		t.Errorf("an unchanged set was held back: %v", held)
	}
}

// smolvm reads a source ending in .tar, .tar.gz or .tgz as an archive on disk, so a repository's
// `image = "x.tar"` was a host file the backend read, and it was not held back.
func TestArchiveImagesAreLocal(t *testing.T) {
	for _, img := range []string{"x.tar", "x.tgz", "x.tar.gz", "a/../../x.tar", "X.TAR", "./rootfs", "/abs", "~/img"} {
		if !LocalImage(img) {
			t.Errorf("%q is a path on this host", img)
		}
		c := Defaults()
		c.Image = img
		if _, held := c.SafeFallback(Defaults()); !slices.Equal(held, []string{"image"}) {
			t.Errorf("%q: held %v", img, held)
		}
	}
	for _, img := range []string{"node:24", "ghcr.io/o/tar:1", "alpine"} {
		if LocalImage(img) {
			t.Errorf("%q is a registry reference", img)
		}
	}
}

// TOML reads nan and inf as floats; NaN compared false with every free-space figure and switched
// the disk check off.
func TestNonFiniteMinFreeIsRefused(t *testing.T) {
	for _, v := range []string{"nan", "-nan", "inf", "+inf", "-inf"} {
		if _, err := load(t, "min_free_gb = "+v); err == nil || !strings.Contains(err.Error(), "min_free_gb") {
			t.Errorf("min_free_gb = %s: %v", v, err)
		}
	}
	op := Defaults()
	c := op
	c.MinFreeGB = op.MinFreeGB / 2
	if _, held := c.SafeFallback(op); !slices.Equal(held, []string{"min_free_gb"}) {
		t.Errorf("a lower margin was not held back: %v", held)
	}
}
