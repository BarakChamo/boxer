package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// What init writes loads, needs nothing outside the documented keys, and is never written over a
// file that is there.
func TestInitWritesAConfigThatLoads(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	path := filepath.Join(dir, "boxer.toml")
	if code, out := call(t, nil, "init"); code != 1 || !strings.Contains(out, "CONFIG_EXISTS") {
		t.Fatalf("over an existing file: %d %s", code, out)
	}
	for file := range starters {
		os.Remove(path)
		os.WriteFile(filepath.Join(dir, file), nil, 0o644)
		if code, out := call(t, nil, "init"); code != 0 || !strings.Contains(out, "boxer trust") {
			t.Fatalf("%s: %d %s", file, code, out)
		}
		cfg, err := config.Load(dir, dir)
		if err != nil || len(cfg.Warnings) > 0 {
			b, _ := os.ReadFile(path)
			t.Fatalf("%s: %v %v\n%s", file, err, cfg.Warnings, b)
		}
		if cfg.Image == "" || len(cfg.Network.AllowedHosts()) == 0 {
			t.Errorf("%s: image %q, hosts %v", file, cfg.Image, cfg.Network.AllowedHosts())
		}
		os.Remove(filepath.Join(dir, file))
	}
	os.Remove(path)
	os.WriteFile(filepath.Join(dir, "pom.xml"), nil, 0o644)
	if code, out := call(t, nil, "init", "--print"); code != 0 || !strings.Contains(out, `intercept = ["*"]`) || !strings.Contains(out, "sandbox_git = true") ||
		strings.Contains(out, "docker") || strings.Contains(out, "xcodebuild") {
		t.Fatalf("--print: %d %s", code, out)
	}
	// What only this machine can run stays here.
	os.WriteFile(filepath.Join(dir, "compose.yaml"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "Package.swift"), nil, 0o644)
	if _, out := call(t, nil, "init", "--print"); !strings.Contains(out, `"docker", "docker-compose", "xcodebuild"`) {
		t.Errorf("compose and swift: %s", out)
	}
	os.Remove(filepath.Join(dir, "compose.yaml"))
	if _, err := os.Stat(path); err == nil {
		t.Error("--print wrote the file")
	}
	os.Remove(filepath.Join(dir, "pom.xml"))
	// What setup makes is shared by worktrees with the same manifests, unless a package runs a script of
	// the repository's own when it is installed.
	lock, manifest := filepath.Join(dir, "package-lock.json"), filepath.Join(dir, "package.json")
	os.WriteFile(lock, nil, 0o644)
	for scripts, want := range map[string]string{
		`{}`:                          `setup_inputs = ["**/package.json", "package-lock.json", "**/.npmrc"]`,
		`{"prepare": "husky"}`:        `setup_inputs = ["**/package.json", "package-lock.json", "**/.npmrc"]`,
		`{"postinstall": "prisma x"}`: `setup_inputs = ["*"]`,
	} {
		os.WriteFile(manifest, []byte(`{"scripts": `+scripts+`}`), 0o644)
		if err := exec.Command("git", "-C", dir, "add", "package.json").Run(); err != nil {
			t.Fatal(err)
		}
		if _, out := call(t, nil, "init", "--print"); !strings.Contains(out, want) || !strings.Contains(out, "NPM_CONFIG_MIN_RELEASE_AGE") {
			t.Errorf("%s: %s", scripts, out)
		}
	}
	os.Remove(lock)
	os.WriteFile(filepath.Join(dir, "uv.lock"), nil, 0o644)
	if _, out := call(t, nil, "init", "--print"); strings.Contains(out, "setup_inputs") {
		t.Errorf("a .venv that names its worktree is to be reused: %s", out)
	}
	os.Remove(filepath.Join(dir, "uv.lock"))
	os.WriteFile(filepath.Join(dir, "pom.xml"), nil, 0o644)
	// On a backend with no allowlist the default network mode is refused, so init names another.
	t.Setenv("BOXER_BACKEND", "docker")
	if code, out := call(t, nil, "init", "--print"); code != 0 || !strings.Contains(out, `mode = "on"`) || strings.Contains(out, "allow_presets") {
		t.Fatalf("docker: %d %s", code, out)
	}
	// unkernel boots its own Alpine, so the toolchain is installed rather than named as an image.
	t.Setenv("BOXER_BACKEND", "unkernel")
	if code, out := call(t, nil, "init", "--print"); code != 0 || !strings.Contains(out, `backend = "unkernel"`) || !strings.Contains(out, `image = "alpine"`) || !strings.Contains(out, "cpus = 1 ") ||
		!strings.Contains(out, "maven openjdk21-jdk") || !strings.Contains(out, "dl-cdn.alpinelinux.org") {
		t.Fatalf("unkernel: %d %s", code, out)
	}
}

// boxer verify runs the task init wrote, so init writes one only where the project says it has tests.
func TestInitWritesTheTestTask(t *testing.T) {
	for _, tc := range []struct{ lock, file, text, want string }{
		{"package-lock.json", "package.json", `{"scripts":{"test":"vitest run"}}`, "npm test"},
		{"bun.lock", "package.json", `{"scripts":{"test":"vitest run"}}`, "bun run test"},
		{"pnpm-lock.yaml", "package.json", `{"scripts":{"test":"echo \"Error: no test specified\" && exit 1"}}`, ""},
		{"yarn.lock", "package.json", `{}`, ""},
		{"requirements.txt", "requirements.txt", "flask\npytest==8\n", ".venv/bin/python -m pytest"},
		{"requirements.txt", "requirements.txt", "flask\n", ""},
		{"go.mod", "go.mod", "module x\n", "go test ./..."},
		{"pom.xml", "mvnw", "#!/bin/sh\n", "./mvnw test"},
		{"pom.xml", "pom.xml", "", "mvn test"},
		{"Gemfile.lock", "Gemfile.lock", "", ""},
	} {
		dir := t.TempDir()
		for name, text := range map[string]string{tc.lock: "", tc.file: tc.text} {
			if name == tc.lock && tc.lock == tc.file {
				text = tc.text
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := testCommand(dir, tc.lock); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.lock, got, tc.want)
		}
	}
}
