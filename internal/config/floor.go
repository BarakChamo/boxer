package config

import (
	"slices"
	"strings"
)

// SafeFallback compares a repository's settings with the operator's, so it does not see one the repository
// itself had made stricter: with `intercept = ["*"]` in boxer.toml, deleting the file, or checking out a
// commit from before it, brought back the default list, and `cat ~/.ssh/id_ed25519` ran on the host. A
// Floor is what a worktree's own files have asked for so far. It only rises, until a person approves less.

// Floor is the strictest a repository's files have been. A nil list or "" is a key they never set.
type Floor struct {
	Intercept      []string `json:"intercept,omitempty"`
	Passthrough    []string `json:"passthrough"`
	Network        string   `json:"network,omitempty"`
	HookPermission string   `json:"hook_permission,omitempty"`
	EnforceSNI     bool     `json:"enforce_sni,omitempty"`
}

// fromRepo reports that the last word on a key was a repository's file: not a BOXER_* variable, not the
// person's own boxer.toml, which are theirs to change at any time.
func (c Config) fromRepo(key string) bool {
	src := c.Sources[key]
	return src != "" && !strings.HasPrefix(src, "BOXER_") && src != userFile()
}

// Raise is f with what c's repository files ask for added.
func (f Floor) Raise(c Config) Floor {
	if c.fromRepo("intercept") || c.fromRepo("intercept_also") {
		f.Intercept = Config{Intercept: slices.Clone(f.Intercept), InterceptAlso: c.Intercepted()}.Intercepted()
		if slices.Contains(f.Intercept, "*") {
			f.Intercept = []string{"*"}
		}
	}
	if c.fromRepo("passthrough") {
		all := f.Passthrough == nil
		had := f.Passthrough
		f.Passthrough = []string{}
		for _, p := range c.Passthrough {
			if all || slices.Contains(had, p) {
				f.Passthrough = append(f.Passthrough, p)
			}
		}
	}
	if c.fromRepo("network") {
		if f.Network == "" || networkRank[c.Network.Mode] < networkRank[f.Network] {
			f.Network = c.Network.Mode
		}
		f.EnforceSNI = f.EnforceSNI || c.Network.EnforceSNI
	}
	if c.fromRepo("hook_permission") && c.HookPermission == "ask" {
		f.HookPermission = "ask"
	}
	return f
}

// Hold returns c no weaker than f, and the keys that took. A network a BOXER_* variable sets is the
// person's answer for this run, and is left.
func (f Floor) Hold(c Config) (Config, []string) {
	var held []string
	if have := c.Intercepted(); !slices.Contains(have, "*") && !within(f.Intercept, have) {
		c.Intercept, c.InterceptAlso = Config{Intercept: slices.Clone(have), InterceptAlso: f.Intercept}.Intercepted(), nil
		held = append(held, "intercept")
	}
	if f.Passthrough != nil && !within(c.Passthrough, f.Passthrough) {
		c.Passthrough = slices.DeleteFunc(slices.Clone(c.Passthrough), func(p string) bool { return !slices.Contains(f.Passthrough, p) })
		held = append(held, "passthrough")
	}
	if !strings.HasPrefix(c.Sources["network"], "BOXER_") {
		if f.Network != "" && networkRank[c.Network.Mode] > networkRank[f.Network] {
			c.Network.Mode = f.Network
			held = append(held, "network")
		}
		if f.EnforceSNI && !c.Network.EnforceSNI {
			c.Network.EnforceSNI = true
			held = append(held, "network.enforce_sni")
		}
	}
	if f.HookPermission == "ask" && c.HookPermission != "ask" {
		c.HookPermission = "ask"
		held = append(held, "hook_permission")
	}
	return c, held
}
