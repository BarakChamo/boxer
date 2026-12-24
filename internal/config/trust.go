package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// The worktree is mounted read-write, so code in the guest can rewrite the repository's boxer.toml
// or devcontainer.json. A handful of keys reach the host when boxer next reads them: `prep` runs
// commands on the host; `mounts`, `build`, `smolfile` and `cache` hand it host paths; `ports`
// publishes guest services on host interfaces; `telemetry.path` and `telemetry.endpoint` say where
// boxer writes and sends; a devcontainer ${localEnv:NAME} copies a host variable into the guest;
// `idle_timeout` and `packs_keep_last` decide when `boxer gc` deletes packs every repository on the
// host shares, and `auto_reclaim` and `reclaim_every` whether and how often an ordinary command runs
// that sweep; and `mode`, `enforcement`, `on_sandbox_unavailable`, `passthrough`,
// `intercept`, `secrets`, `env_passthrough`, `network`, `backend`, `isolation`, `integration`,
// `[urls]` and the [harness] tables decide what a command may reach. A repository file that changes those keys is
// trusted only once a person approves it with `boxer trust`; until then each key keeps the value
// the operator set (boxer's default, the user's own boxer.toml, a BOXER_* variable), which the
// guest cannot write. Each key is held under its own condition (SafeFallback): an enforcement key
// only when it loosens the operator's, a list of host paths or names only when it adds to theirs,
// and a few, such as prep and build, on any change at all; an image only when it is a local path,
// min_free_gb only when it lowers the operator's margin, and snapshots only when it turns them off.
// Everything else (a registry image, cpus and memory, which only size the sandbox, tasks, ready) takes
// effect without a prompt.

// LoadOperator is the configuration the person running boxer set outside any repository: boxer's
// defaults, the user's own boxer.toml and BOXER_* variables. Nothing in a sandbox can write these,
// so they are what a held-back key falls back to.
func LoadOperator() (Config, error) {
	return LoadFiles(userFile())
}

// LocalImage reports an image that names a path on this machine rather than a registry reference:
// the paths box.IsLocalImage treats as a `docker save` archive or a rootfs directory. smolvm also
// reads any source ending in .tar, .tar.gz or .tgz as an archive on disk, wherever it points
// ("x.tar", "a/../../x.tar"), so those are local too. The suffix is compared without case: holding
// back a registry image that happens to end that way costs a prompt, and missing an archive hands
// the guest a host file.
func LocalImage(image string) bool {
	lower := strings.ToLower(image)
	return image == "-" || strings.HasPrefix(image, "./") || strings.HasPrefix(image, "../") ||
		strings.HasPrefix(image, "/") || strings.HasPrefix(image, "~/") ||
		strings.HasSuffix(lower, ".tar") || strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz")
}

// HostDigest is a hash of the values a change to which could reach the host. It is stable across
// runs and across reordering within a list, so an unrelated edit does not re-prompt.
func (c Config) HostDigest() string {
	var b strings.Builder
	add := func(k string, vs ...string) {
		fmt.Fprintf(&b, "%s\x00", k)
		for _, v := range vs {
			fmt.Fprintf(&b, "%s\x00", v)
		}
	}
	addList := func(k string, vs []string) {
		s := append([]string(nil), vs...)
		sort.Strings(s)
		add(k, s...)
	}
	add("mode", c.Mode)
	add("enforcement", c.Enforcement)
	addList("intercept", c.Intercept)
	addList("intercept_also", c.InterceptAlso)
	addList("passthrough", c.Passthrough)
	addList("prep", c.Prep.Commands)
	add("prep_target", c.Prep.Target)
	addList("mounts", c.Mounts)
	add("build", c.Build, c.BuildContext)
	add("smolfile", c.Smolfile)
	addList("secrets", c.Secrets)
	addList("env_passthrough", c.EnvPassthrough)
	add("network", c.Network.Mode)
	add("dns", c.Network.DNS)
	add("integration", c.Integration)
	addList("allow_hosts", c.Network.AllowHosts)
	addList("allow_presets", c.Network.AllowPresets)
	addList("ports", c.Network.Ports)
	add("on_sandbox_unavailable", c.OnSandboxUnavailable)
	add("telemetry_path", c.Telemetry.Path)
	add("telemetry_endpoint", c.Telemetry.Endpoint)
	add("backend", c.Backend)
	add("isolation", c.Isolation)
	add("cache", fmt.Sprint(c.Cache.Enabled))
	addList("cache_managers", c.Cache.Managers)
	add("urls", fmt.Sprint(c.URLs.Enabled), c.URLs.Provider, c.URLs.Name)
	for _, port := range slices.Sorted(maps.Keys(c.URLs.Names)) {
		add("urls.names."+port, c.URLs.Names[port])
	}
	addList("local_env", c.LocalEnv)
	add("idle_timeout", c.IdleTimeout)
	add("packs_keep_last", fmt.Sprint(c.PacksKeepLast))
	add("auto_reclaim", fmt.Sprint(c.AutoReclaim), c.ReclaimEvery)
	// Added only when they can be held, so a configuration approved before they were held keeps
	// its approval.
	if LocalImage(c.Image) {
		add("image", c.Image)
	}
	if c.MinFreeGB != Defaults().MinFreeGB {
		add("min_free_gb", fmt.Sprint(c.MinFreeGB))
	}
	if c.HookPermission != Defaults().HookPermission {
		add("hook_permission", c.HookPermission)
	}
	if c.Network.EnforceSNI {
		add("enforce_sni", "true")
	}
	if c.SandboxGit {
		add("sandbox_git", "true")
	}
	if !c.Snapshots {
		add("snapshots", "false")
	}
	for _, name := range c.harnessNamesSorted() {
		h := c.Harness[name]
		add("harness."+name, h.Mode, h.Enforcement, h.Isolation)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func (c Config) harnessNamesSorted() []string {
	names := make([]string, 0, len(c.Harness))
	for n := range c.Harness {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func sameList(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ac, bc := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(ac)
	sort.Strings(bc)
	return slices.Equal(ac, bc)
}

// within reports whether every entry of a is also in b: a list that only drops entries tightens.
func within(a, b []string) bool {
	for _, v := range a {
		if !slices.Contains(b, v) {
			return false
		}
	}
	return true
}

var networkRank = map[string]int{"off": 0, "allowlist": 1, "on": 2}

// enforcementRank orders enforcement by what it leaves to the host. "both" and "shim" put a PATH
// shim in front of every intercepted program and let the hook route commands; "hook" leaves the
// shims to run a program on the host, which catches what a hook never sees (a script that calls
// node); "audit" runs everything on the host.
var enforcementRank = map[string]int{"audit": 0, "hook": 1, "shim": 2, "both": 2}

// lifetime reads idle_timeout for comparison: "never", or anything that is not a duration, keeps
// forever.
func lifetime(s string) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return math.MaxInt64
}

// keepCount reads packs_keep_last for comparison: 0 keeps every pack.
func keepCount(n int) int {
	if n <= 0 {
		return math.MaxInt
	}
	return n
}

func sameURLs(a, b URLsConfig) bool {
	return a.Enabled == b.Enabled && a.Provider == b.Provider && a.Name == b.Name && maps.Equal(a.Names, b.Names)
}

// SafeFallback returns this configuration with every key that reaches the host brought back to
// no weaker than base, the operator's configuration (LoadOperator): what boxer uses while a
// repository's own configuration is not yet trusted. A key that already tightens the sandbox is
// kept — more interception, a narrower network, a refused command cannot be turned against the
// host — so only a value that reaches the host or loosens it is changed. It also returns the keys
// it changed, for a warning; an empty list means nothing needs approval.
func (c Config) SafeFallback(base Config) (Config, []string) {
	out := c
	var changed []string
	hold := func(name string, cond bool, revert func()) {
		if cond {
			revert()
			changed = append(changed, name)
		}
	}

	// Exposing keys: anything the operator did not set is reverted. These run host commands, hand
	// the sandbox host paths, publish its ports or say where boxer writes on the host.
	hold("prep", !slices.Equal(c.Prep.Commands, base.Prep.Commands) || c.Prep.Target != base.Prep.Target, func() { out.Prep = base.Prep })
	hold("mounts", !within(c.Mounts, base.Mounts), func() { out.Mounts = base.Mounts })
	// It shows the guest the repository's history, and brings the commits made there back into it.
	hold("sandbox_git", c.SandboxGit && !base.SandboxGit, func() { out.SandboxGit = false })
	hold("build", c.Build != base.Build || c.BuildContext != base.BuildContext, func() {
		out.Build, out.BuildContext = base.Build, base.BuildContext
	})
	hold("smolfile", c.Smolfile != base.Smolfile, func() { out.Smolfile = base.Smolfile })
	// A local image (a rootfs directory, a `docker save` archive) is a host path the backend reads
	// and boots, as a mount hands one over; an image pulled from a registry is not held.
	hold("image", c.Image != base.Image && LocalImage(c.Image), func() { out.Image = base.Image })
	// min_free_gb is the host's disk margin boxer will not spend on its cache; 0 switches it off.
	hold("min_free_gb", c.MinFreeGB < base.MinFreeGB, func() { out.MinFreeGB = base.MinFreeGB })
	hold("cache", c.Cache.Enabled && (!base.Cache.Enabled || !sameList(c.Cache.Managers, base.Cache.Managers)),
		func() { out.Cache = base.Cache })
	hold("secrets", !within(c.Secrets, base.Secrets), func() { out.Secrets = base.Secrets })
	hold("env_passthrough", !within(c.EnvPassthrough, base.EnvPassthrough), func() { out.EnvPassthrough = base.EnvPassthrough })
	hold("network.ports", !within(c.Network.Ports, base.Network.Ports), func() { out.Network.Ports = base.Network.Ports })
	hold("telemetry.path", c.Telemetry.Path != base.Telemetry.Path, func() { out.Telemetry.Path = base.Telemetry.Path })
	hold("telemetry.endpoint", c.Telemetry.Endpoint != base.Telemetry.Endpoint, func() { out.Telemetry.Endpoint = base.Telemetry.Endpoint })
	// A proxy on the host serves these names, shared by every repository: a guest that renames
	// its URLs can take another project's name, so any change is held while they are on.
	hold("urls", c.URLs.Enabled && !sameURLs(c.URLs, base.URLs), func() { out.URLs = base.URLs })
	// A ${localEnv:NAME} in devcontainer.json copies a host variable into the guest. Reverting this
	// list only names what was held; the values are already in the strings that used them, so the
	// trust step reads the files again without the host's variables (LoadWithoutHostEnv).
	hold("localEnv", !within(c.LocalEnv, base.LocalEnv), func() { out.LocalEnv = base.LocalEnv })
	// `boxer gc` ages and trims the pack cache by the configuration where it runs, and packs are
	// shared by every repository on the host: a shorter life or a smaller cache deletes theirs.
	hold("idle_timeout", lifetime(c.IdleTimeout) < lifetime(base.IdleTimeout), func() { out.IdleTimeout = base.IdleTimeout })
	hold("packs_keep_last", keepCount(c.PacksKeepLast) < keepCount(base.PacksKeepLast), func() { out.PacksKeepLast = base.PacksKeepLast })
	// The same sweep runs from any command when auto_reclaim is on: an operator who turned it off
	// does not get it back from a repository, nor more often than they set.
	hold("auto_reclaim", c.AutoReclaim && !base.AutoReclaim, func() { out.AutoReclaim = base.AutoReclaim })
	hold("reclaim_every", lifetime(c.ReclaimEvery) < lifetime(base.ReclaimEvery), func() { out.ReclaimEvery = base.ReclaimEvery })

	// Enforcement keys: hold back only a loosening, keep a tightening.
	// "off" runs everything on the host; "tool" and "rewrite" sandbox.
	hold("mode", c.Mode == "off" && base.Mode != "off", func() { out.Mode = base.Mode })
	hold("enforcement", enforcementRank[c.Enforcement] < enforcementRank[base.Enforcement], func() { out.Enforcement = base.Enforcement })
	// "passthrough" runs on the host when the sandbox cannot start.
	hold("on_sandbox_unavailable", c.OnSandboxUnavailable == "passthrough" && base.OnSandboxUnavailable != "passthrough",
		func() { out.OnSandboxUnavailable = base.OnSandboxUnavailable })
	hold("hook_permission", c.HookPermission == "allow" && base.HookPermission == "ask", func() { out.HookPermission = base.HookPermission })
	hold("snapshots", !c.Snapshots && base.Snapshots, func() { out.Snapshots = true })
	hold("network.enforce_sni", !c.Network.EnforceSNI && base.Network.EnforceSNI, func() { out.Network.EnforceSNI = true })
	// smolvm gives each sandbox its own kernel; a container shares the host's.
	hold("backend", c.Backend != base.Backend && c.Backend != "smolvm", func() { out.Backend = base.Backend })
	// "repo" shares one sandbox between every worktree of the repository.
	hold("isolation", c.Isolation == "repo" && base.Isolation != "repo", func() { out.Isolation = base.Isolation })
	// Intercept at least the operator's set: a guest that narrowed it does not get commands run on
	// the host, and `["*"]` (everything) is kept. The set is intercept and intercept_also together
	// (Intercepted): comparing intercept alone let a repository's `intercept_also = []` drop the
	// programs the operator added there, and they ran on the host unasked.
	if !slices.Contains(c.Intercept, "*") {
		have := c.Intercepted()
		var missing []string
		for _, p := range base.Intercepted() {
			if !slices.Contains(have, p) {
				missing = append(missing, p)
			}
		}
		hold("intercept", len(missing) > 0, func() { out.Intercept = append(slices.Clone(c.Intercept), missing...) })
	}
	// Passthrough no more than the operator's: a guest-added passthrough (a build tool, a shell)
	// is dropped, so it cannot move a command onto the host.
	var keptPass []string
	for _, p := range c.Passthrough {
		if slices.Contains(base.Passthrough, p) {
			keptPass = append(keptPass, p)
		}
	}
	hold("passthrough", !sameList(keptPass, c.Passthrough), func() { out.Passthrough = keptPass })
	// Network no wider than the operator's, and no hosts the operator did not allow. Hosts only
	// count under "allowlist": with the network on or off they do nothing, and holding them there
	// warned about a key with no effect.
	wider := networkRank[c.Network.Mode] > networkRank[base.Network.Mode]
	mode := c.Network.Mode
	if wider {
		mode = base.Network.Mode
	}
	hold("network", wider || mode == "allowlist" &&
		(!within(c.Network.AllowHosts, base.Network.AllowHosts) || !within(c.Network.AllowPresets, base.Network.AllowPresets)),
		func() {
			out.Network.Mode = mode
			out.Network.AllowHosts, out.Network.AllowPresets = base.Network.AllowHosts, base.Network.AllowPresets
		})
	// "inside" mounts every harness's config directory from the host, credentials included, and
	// opens the model hosts: a repository must not grant itself that.
	hold("integration", c.Integration == "inside" && base.Integration != "inside", func() { out.Integration = base.Integration })
	// The resolver a networked guest asks; a guest-chosen one is a channel the operator did not open.
	hold("network.dns", c.Network.DNS != base.Network.DNS, func() { out.Network.DNS = base.Network.DNS })
	// Harness overrides can loosen (a per-harness mode = "off"); keep the operator's.
	hold("harness", !maps.Equal(c.Harness, base.Harness), func() { out.Harness = base.Harness })
	return out, changed
}

// Proposed is the value this configuration gives a key SafeFallback names, for `boxer trust` to
// show before it is approved. Call it on the configuration LoadPair reads for showing, where a
// ${localEnv:NAME} stays that text: the value is the host's, not the file's, and is not printed,
// but where it goes is.
func (c Config) Proposed(key string) string {
	type m = map[string]any
	harness := m{}
	for name, h := range c.Harness {
		harness[name] = m{"mode": h.Mode, "enforcement": h.Enforcement, "isolation": h.Isolation}
	}
	v, ok := m{
		"prep":   m{"commands": c.Prep.Commands, "target": c.Prep.Target},
		"mounts": c.Mounts, "build": m{"build": c.Build, "build_context": c.BuildContext}, "smolfile": c.Smolfile,
		"cache":   m{"enabled": c.Cache.Enabled, "managers": c.Cache.Managers},
		"secrets": c.Secrets, "env_passthrough": c.EnvPassthrough, "network.ports": c.Network.Ports,
		"telemetry.path": c.Telemetry.Path, "telemetry.endpoint": c.Telemetry.Endpoint,
		"urls":         m{"enabled": c.URLs.Enabled, "provider": c.URLs.Provider, "name": c.URLs.Name, "names": c.URLs.Names},
		"idle_timeout": c.IdleTimeout, "packs_keep_last": c.PacksKeepLast, "auto_reclaim": c.AutoReclaim,
		"reclaim_every": c.ReclaimEvery, "mode": c.Mode, "enforcement": c.Enforcement,
		"on_sandbox_unavailable": c.OnSandboxUnavailable, "backend": c.Backend, "isolation": c.Isolation,
		"intercept": c.Intercepted(), "passthrough": c.Passthrough,
		"network":     m{"mode": c.Network.Mode, "allow_hosts": c.Network.AllowHosts, "allow_presets": c.Network.AllowPresets},
		"integration": c.Integration, "network.dns": c.Network.DNS, "harness": harness,
		"image": c.Image, "min_free_gb": c.MinFreeGB, "hook_permission": c.HookPermission,
		"network.enforce_sni": c.Network.EnforceSNI, "sandbox_git": c.SandboxGit,
		"snapshots": c.Snapshots,
	}[key]
	if !ok {
		return ""
	}
	b, _ := json.Marshal(v)
	return localEnvPlaceholder.ReplaceAllString(string(b), "$${localEnv:$1}")
}

// localEnvPlaceholder is how LoadPair's shown configuration marks a host variable, once encoded
// as JSON.
var localEnvPlaceholder = regexp.MustCompile(`\\u0000(.*?)\\u0000`)
