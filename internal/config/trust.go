package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// The worktree is mounted read-write, so code in the guest can rewrite the repository's boxer.toml
// or devcontainer.json. A handful of keys reach the host when boxer next reads them: `prep` runs
// commands on the host; `mounts`, `build`, `smolfile` and `cache` hand it host paths; `ports`
// publishes guest services on host interfaces; `telemetry.path` and `telemetry.endpoint` say where
// boxer writes and sends; and `mode`, `enforcement`, `on_sandbox_unavailable`, `passthrough`,
// `intercept`, `secrets`, `env_passthrough`, `network`, `backend`, `isolation`, `integration`,
// `[urls]` and the [harness] tables decide what a command may reach. A repository file that changes those keys is
// trusted only once a person approves it with `boxer trust`; until then each key keeps the value
// the operator set (boxer's default, the user's own boxer.toml, a BOXER_* variable), which the
// guest cannot write. A file that only tightens the sandbox (intercepts more, opens less) is not
// held back, because it cannot be used against the host; everything else (image, cpus, tasks,
// ready) takes effect without a prompt.

// LoadOperator is the configuration the person running boxer set outside any repository: boxer's
// defaults, the user's own boxer.toml and BOXER_* variables. Nothing in a sandbox can write these,
// so they are what a held-back key falls back to.
func LoadOperator() (Config, error) {
	return LoadFiles(userFile())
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
	add("urls", fmt.Sprint(c.URLs.Enabled))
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
	hold("prep", !slices.Equal(c.Prep.Commands, base.Prep.Commands), func() { out.Prep = base.Prep })
	hold("mounts", !within(c.Mounts, base.Mounts), func() { out.Mounts = base.Mounts })
	hold("build", c.Build != base.Build || c.BuildContext != base.BuildContext, func() {
		out.Build, out.BuildContext = base.Build, base.BuildContext
	})
	hold("smolfile", c.Smolfile != base.Smolfile, func() { out.Smolfile = base.Smolfile })
	hold("cache", c.Cache.Enabled && (!base.Cache.Enabled || !sameList(c.Cache.Managers, base.Cache.Managers)),
		func() { out.Cache = base.Cache })
	hold("secrets", !within(c.Secrets, base.Secrets), func() { out.Secrets = base.Secrets })
	hold("env_passthrough", !within(c.EnvPassthrough, base.EnvPassthrough), func() { out.EnvPassthrough = base.EnvPassthrough })
	hold("network.ports", !within(c.Network.Ports, base.Network.Ports), func() { out.Network.Ports = base.Network.Ports })
	hold("telemetry.path", c.Telemetry.Path != base.Telemetry.Path, func() { out.Telemetry.Path = base.Telemetry.Path })
	hold("telemetry.endpoint", c.Telemetry.Endpoint != base.Telemetry.Endpoint, func() { out.Telemetry.Endpoint = base.Telemetry.Endpoint })
	hold("urls", c.URLs.Enabled && !base.URLs.Enabled, func() { out.URLs = base.URLs })

	// Enforcement keys: hold back only a loosening, keep a tightening.
	// "off" runs everything on the host; "tool" and "rewrite" sandbox.
	hold("mode", c.Mode == "off" && base.Mode != "off", func() { out.Mode = base.Mode })
	// "audit" runs the command on the host and only logs.
	hold("enforcement", c.Enforcement == "audit" && base.Enforcement != "audit", func() { out.Enforcement = base.Enforcement })
	// "passthrough" runs on the host when the sandbox cannot start.
	hold("on_sandbox_unavailable", c.OnSandboxUnavailable == "passthrough" && base.OnSandboxUnavailable != "passthrough",
		func() { out.OnSandboxUnavailable = base.OnSandboxUnavailable })
	// smolvm gives each sandbox its own kernel; a container shares the host's.
	hold("backend", c.Backend != base.Backend && c.Backend != "smolvm", func() { out.Backend = base.Backend })
	// "repo" shares one sandbox between every worktree of the repository.
	hold("isolation", c.Isolation == "repo" && base.Isolation != "repo", func() { out.Isolation = base.Isolation })
	// Intercept at least the operator's set: a guest that narrowed it does not get commands run on
	// the host, and `["*"]` (everything) is kept.
	if !slices.Contains(c.Intercept, "*") {
		union := append([]string(nil), c.Intercept...)
		for _, p := range base.Intercept {
			if !slices.Contains(union, p) {
				union = append(union, p)
			}
		}
		hold("intercept", !sameList(union, c.Intercept), func() { out.Intercept = union })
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
	// Network no wider than the operator's, and no hosts the operator did not allow.
	hold("network", networkRank[c.Network.Mode] > networkRank[base.Network.Mode] ||
		!within(c.Network.AllowHosts, base.Network.AllowHosts) || !within(c.Network.AllowPresets, base.Network.AllowPresets),
		func() {
			if networkRank[c.Network.Mode] > networkRank[base.Network.Mode] {
				out.Network.Mode = base.Network.Mode
			}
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
