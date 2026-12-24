package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// starters are the settings a project needs beyond its image, by the lockfile box.Image reads the
// image from. Each setup line installs into the worktree, which is where setup's work is kept.
var starters = map[string]struct{ imageSetup, setup, presets, hosts []string }{
	"Gemfile.lock":      {setup: []string{"bundle config set --local path vendor/bundle && bundle install"}, presets: []string{"rubygems"}},
	"pom.xml":           {presets: []string{"maven"}},
	"build.gradle":      {presets: []string{"gradle"}},
	"build.gradle.kts":  {presets: []string{"gradle"}},
	"bun.lock":          {setup: []string{"bun install --frozen-lockfile"}, presets: []string{"npm"}},
	"bun.lockb":         {setup: []string{"bun install --frozen-lockfile"}, presets: []string{"npm"}},
	"pnpm-lock.yaml":    {imageSetup: []string{"corepack enable"}, setup: []string{"pnpm install --frozen-lockfile"}, presets: []string{"npm"}},
	"package-lock.json": {setup: []string{"npm ci"}, presets: []string{"npm"}},
	"yarn.lock":         {imageSetup: []string{"corepack enable"}, setup: []string{"yarn install --frozen-lockfile"}, presets: []string{"yarn"}},
	"uv.lock":           {imageSetup: []string{"pip install --no-cache-dir uv"}, setup: []string{"uv sync"}, presets: []string{"pypi"}},
	"requirements.txt":  {setup: []string{"python -m venv .venv && .venv/bin/pip install -r requirements.txt"}, presets: []string{"pypi"}},
	"pyproject.toml":    {setup: []string{"python -m venv .venv && .venv/bin/pip install -e ."}, presets: []string{"pypi"}},
	"Cargo.lock":        {presets: []string{"crates"}},
	"go.sum":            {presets: []string{"go"}},
	"go.mod":            {presets: []string{"go"}},
	"composer.lock":     {setup: []string{"composer install"}, presets: []string{"github"}, hosts: []string{"repo.packagist.org"}},
	"mix.lock":          {setup: []string{"mix local.hex --force && mix deps.get"}, hosts: []string{"repo.hex.pm", "builds.hex.pm"}},
}

// alpinePackages are the toolchains to install where the image is unkernel's own Alpine rather than the
// language's. bun has none there.
var alpinePackages = map[string]string{
	"Gemfile.lock":      "ruby ruby-dev build-base",
	"pom.xml":           "maven openjdk21-jdk",
	"build.gradle":      "gradle openjdk21-jdk",
	"build.gradle.kts":  "gradle openjdk21-jdk",
	"pnpm-lock.yaml":    "nodejs pnpm",
	"package-lock.json": "nodejs npm",
	"yarn.lock":         "nodejs yarn",
	"uv.lock":           "python3 uv",
	"requirements.txt":  "python3 py3-pip",
	"pyproject.toml":    "python3 py3-pip",
	"Cargo.lock":        "cargo",
	"go.sum":            "go",
	"go.mod":            "go",
	"composer.lock":     "composer",
	"mix.lock":          "elixir",
}

// initCmd writes a boxer.toml for the project it finds, and says what to do next.
func initCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	show := fs.Bool("print", false, "print the file instead of writing it")
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: boxer init [--print]")
		return 2
	}
	e, err := box.Resolve("", "", scope.Identity{})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	path := filepath.Join(e.Scope.Root, "boxer.toml")
	if _, err := os.Lstat(path); err == nil && !*show {
		fmt.Fprintln(stderr, (&box.Error{Reason: path + " already exists; not touching it", Cause: "CONFIG_EXISTS", Scope: e.Scope,
			Fix: "boxer init --print (shows what it would write)"}).Error())
		return 1
	}
	backend := e.Cfg.Backend
	if e.Cfg.Sources["backend"] == "" {
		backend = installedBackend(backend)
	}
	text := starterConfig(e, backend)
	if *show {
		fmt.Fprint(stdout, text)
		return 0
	}
	// O_EXCL: a file that appeared since the check above is someone's.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err == nil {
		_, err = f.WriteString(text)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "boxer: could not write %s: %v\n", path, err)
		return 1
	}
	fmt.Fprintf(stdout, "boxer: wrote %s\n\nNext:\n", path)
	b, err := vm.Default(backend)
	if err == nil && !vm.Installed(b) {
		fmt.Fprintf(stdout, "  %s\n", box.InstallBackend(backend, runtime.GOOS))
	}
	fmt.Fprint(stdout, "  boxer trust --repo      read the settings that reach your machine, and approve them for every worktree\n"+
		"  boxer up                create this worktree's sandbox\n"+
		"  boxer install <agent>   connect your agent: claude-code, codex, ... (boxer integrations lists them)\n")
	return 0
}

// installedBackend is the default backend when its program is on this host, and otherwise the first
// one that is.
func installedBackend(def string) string {
	for _, name := range append([]string{def}, vm.Names...) {
		if b, err := vm.Default(name); err == nil && vm.Installed(b) {
			return name
		}
	}
	return def
}

// setupInputs are the files the starter setup's result depends on. For a JavaScript project whose
// packages run nothing of their own on install those are the manifests and the lockfile; for any other,
// everything git tracks, which is always right and makes only worktrees of the same content share.
func setupInputs(e *box.Env, lockfile string) []string {
	all := []string{"*"}
	more, js := map[string][]string{
		"package-lock.json": nil,
		"bun.lock":          {"**/bunfig.toml", "patches/**"},
		"bun.lockb":         {"**/bunfig.toml", "patches/**"},
		"pnpm-lock.yaml":    {"pnpm-workspace.yaml", ".pnpmfile.cjs", "patches/**"},
		"yarn.lock":         {".yarnrc", ".yarnrc.yml", ".yarn/**"},
	}[lockfile]
	if !js {
		return all
	}
	out, err := scope.GitCommand(e.Scope.Root, "ls-files", "-z", "--", ":(top,glob)**/package.json").Output()
	if err != nil {
		return all
	}
	for _, p := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		b, err := config.ReadGuestFile(filepath.Join(e.Scope.Root, p), e.Scope.Root, 4<<20)
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if err != nil || json.Unmarshal(b, &pkg) != nil {
			return all
		}
		for _, name := range []string{"preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare"} {
			// husky's writes one folder and a git setting, whatever is in the repository.
			if run := pkg.Scripts[name]; run != "" && run != "husky" && run != "husky install" {
				return all
			}
		}
	}
	return append([]string{"**/package.json", lockfile, "**/.npmrc"}, more...)
}

// testCommand is what runs the project's tests, or "" when nothing here says so.
func testCommand(root, lockfile string) string {
	has := func(name, text string) bool {
		b, err := config.ReadGuestFile(filepath.Join(root, name), root, 4<<20)
		return err == nil && strings.Contains(string(b), text)
	}
	or := func(wrapper, program string) string {
		if has(wrapper, "") {
			return "./" + wrapper + " test"
		}
		return program + " test"
	}
	switch lockfile {
	case "package-lock.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb":
		b, _ := config.ReadGuestFile(filepath.Join(root, "package.json"), root, 4<<20)
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		// `npm init` writes a test script that only fails.
		if json.Unmarshal(b, &pkg) != nil || pkg.Scripts["test"] == "" || strings.Contains(pkg.Scripts["test"], "no test specified") {
			return ""
		}
		pm := map[string]string{"package-lock.json": "npm", "pnpm-lock.yaml": "pnpm", "yarn.lock": "yarn"}[lockfile]
		return cmp.Or(pm, "bun run") + " test" // `bun test` is bun's own runner
	case "uv.lock":
		if has(lockfile, "name = \"pytest\"") {
			return "uv run pytest"
		}
	case "requirements.txt", "pyproject.toml":
		if has(lockfile, "pytest") {
			return ".venv/bin/python -m pytest"
		}
	case "go.sum", "go.mod":
		return "go test ./..."
	case "Cargo.lock":
		return "cargo test"
	case "mix.lock":
		return "mix test"
	case "pom.xml":
		return or("mvnw", "mvn")
	case "build.gradle", "build.gradle.kts":
		return or("gradlew", "gradle")
	}
	return ""
}

func starterConfig(e *box.Env, backend string) string {
	var b strings.Builder
	b.WriteString("# How boxer runs this project's commands in a sandbox per worktree.\n" +
		"# Every key: https://barakchamo.github.io/boxer/docs/reference/configuration\n\n")
	// Written even when the environment chose it: the network mode and setup below are for it.
	if backend != "smolvm" {
		fmt.Fprintf(&b, "backend = %q\n", backend)
	}
	// A devcontainer.json already says what the sandbox is made of.
	inDevcontainer := strings.Contains(e.Cfg.Sources["image"]+e.Cfg.Sources["build"], "devcontainer")
	file, image := box.DetectedImage(e.Scope.Root)
	st := starters[file]
	if backend == "unkernel" {
		image, st.imageSetup, st.hosts = "alpine", nil, append([]string{"dl-cdn.alpinelinux.org"}, st.hosts...)
		if pkgs := alpinePackages[file]; pkgs != "" {
			// Most toolchains are in the community repository, which the image leaves out.
			st.imageSetup = []string{"sed -i 'p;s/main$/community/' /etc/apk/repositories", "apk add --no-cache " + pkgs}
		}
		if file == "pnpm-lock.yaml" {
			// pnpm keeps a WAL-mode SQLite index in its store, which unkernel's mounts cannot hold.
			st.imageSetup = append(st.imageSetup, "pnpm config set --global store-dir /root/.pnpm-store")
		}
	}
	list := func(key string, vals []string) {
		if len(vals) > 0 {
			fmt.Fprintf(&b, "%s = [%s]\n", key, quoteJoin(vals))
		}
	}
	files := func(patterns ...string) bool {
		for _, p := range patterns {
			if m, _ := filepath.Glob(filepath.Join(e.Scope.Root, p)); len(m) > 0 {
				return true
			}
		}
		return false
	}
	if !inDevcontainer {
		// What an agent types all day, and git for the hooks and the tools that ask it something. The
		// maven and gradle images have git already, and are Ubuntu's.
		tools := []string{"git", "curl", "ripgrep", "jq"}
		if files(".pre-commit-config.yaml") {
			tools = append(tools, "pre-commit")
			st.presets = append(slices.Clone(st.presets), "github", "pypi")
		}
		switch {
		case backend == "unkernel":
			st.imageSetup = append(st.imageSetup, "apk add --no-cache "+strings.Join(tools, " "))
		case strings.Contains(image, "alpine") || strings.HasPrefix(image, "composer:"):
			st.imageSetup = append([]string{"apk add --no-cache " + strings.Join(tools, " ")}, st.imageSetup...)
			st.presets = append(slices.Clone(st.presets), "alpine")
		case !strings.HasPrefix(image, "maven:") && !strings.HasPrefix(image, "gradle:"):
			st.imageSetup = append([]string{"apt-get update && apt-get install -y --no-install-recommends ca-certificates procps " + strings.Join(tools, " ")}, st.imageSetup...)
			st.presets = append(slices.Clone(st.presets), "debian")
		}
		if !strings.Contains(image, "/") && backend != "unkernel" {
			image = "mirror.gcr.io/library/" + image // Docker Hub's official images, without its pull quota
		}
		why := "from " + file
		if backend == "unkernel" {
			why = "unkernel boots its own alpine or debian; image_setup installs your toolchain"
		} else if file == "" {
			why = "no lockfile found; name an image with your toolchain"
		}
		fmt.Fprintf(&b, "image = %q  # %s\n", image, why)
		if backend == "unkernel" {
			b.WriteString("cpus = 1  # Node crashed now and then with 4; raise it for builds that use more\n")
		}
		list("image_setup", st.imageSetup)
		list("setup", st.setup)
		// A Python environment names its own path, which mount_at = "host" makes another in each worktree.
		movable := !slices.Contains([]string{"uv.lock", "requirements.txt", "pyproject.toml"}, file) || !config.Mountable(e.Scope.Root)
		if in := setupInputs(e, file); len(st.setup) > 0 && movable {
			b.WriteString("# Another worktree with the same copies of these gets a clone of what setup made, and skips it.\n")
			list("setup_inputs", in)
		}
	}
	b.WriteString("\n# Every command runs in the sandbox, at the path it has here, and git works there. The programs in\n" +
		"# passthrough run on this machine, with your logins; the hooks git runs go to the sandbox.\nintercept = [\"*\"]\n")
	if config.Mountable(e.Scope.Root) {
		b.WriteString("mount_at = \"host\"\n")
	}
	b.WriteString("sandbox_git = true\n")
	here := config.Defaults().Passthrough
	if files("Dockerfile*", "compose.y*ml", "docker-compose*.y*ml") {
		here = append(here, "docker", "docker-compose")
	}
	if files("*.xcodeproj", "*.xcworkspace", "Package.swift", "ios") {
		here = append(here, "xcodebuild", "xcrun", "swift", "pod") // these need a Mac
	}
	list("passthrough", here)
	b.WriteString("\n# A dev server in every worktree. It must listen on 0.0.0.0, and needs `ports` below.\n" +
		"# start = [\"npm run dev -- --host 0.0.0.0 --port 3000\"]\n")
	if file == "package-lock.json" && !inDevcontainer {
		b.WriteString("\n[env]\nNPM_CONFIG_MIN_RELEASE_AGE = \"3\"  # days: `npm install <new package>` skips a release younger than this\n")
	}
	b.WriteString("\n[tasks]\n")
	if test := testCommand(e.Scope.Root, file); test != "" {
		fmt.Fprintf(&b, "test = %q  # what `boxer verify` runs on a commit\n", test)
	} else {
		b.WriteString("# test = \"...\"  # what `boxer verify` runs on a commit\n")
	}
	b.WriteString("\n[network]\n")
	if d, err := vm.Default(backend); err == nil && !vm.CapsOf(d).Allowlist {
		fmt.Fprintf(&b, "mode = \"on\"  # %s cannot limit the network to a list of hosts; \"off\" cuts it\n", backend)
	} else {
		list("allow_presets", st.presets)
		list("allow_hosts", st.hosts)
		if len(st.presets)+len(st.hosts) == 0 {
			b.WriteString("# allow_presets = [\"npm\"]  # nothing is reachable until it is named here\n")
		}
	}
	b.WriteString("# ports = [\"auto:3000\"]  # a free host port per worktree; `boxer url` prints it\n")
	return b.String()
}
