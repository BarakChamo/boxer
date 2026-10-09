package box

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// trustPath holds the host-affecting configuration a person approved for one worktree. Trust is
// per worktree: approving one does not approve its forks or another checkout of the same
// repository. The key is the worktree's own, not the sandbox's, because the sandbox's depends on
// isolation and the session, and an approval would expire with the session that gave it.
func trustPath(worktree string) string {
	s, _ := scope.Resolve("worktree", "", scope.Git{Toplevel: worktree}, scope.Identity{})
	return filepath.Join(stateRoot(), "trust", s.Key)
}

// trusted reports whether digest is the host-affecting configuration last approved for worktree.
func trusted(worktree, digest string) bool {
	if worktree == "" {
		return false
	}
	b, err := os.ReadFile(trustPath(worktree))
	return err == nil && strings.TrimSpace(string(b)) == digest
}

// Trust records digest as approved for the worktree, so its host-affecting keys take effect.
func Trust(worktree, digest string) error {
	p := trustPath(worktree)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(digest+"\n"), 0o644)
}

// trustAllEnv, when set, trusts every configuration without a record: for CI and the test harness,
// where there is no person to approve one and the repository is the operator's own.
const trustAllEnv = "BOXER_TRUST"

// trustValueOut is where warnTrustValue writes; a variable so a test can read it.
var trustValueOut io.Writer = os.Stderr

var trustValueOnce sync.Once

// warnTrustValue says, once a process, that a BOXER_TRUST other than 1 approves nothing. It read
// as approval to whoever set it, and it was named only inside the held-back warning, which status,
// tasks and `trust --show` do not print, so those said nothing at all. Every reader of the
// configuration comes through LoadTrusted or CheckTrust, which call this.
func warnTrustValue() {
	if v := os.Getenv(trustAllEnv); v != "" && v != "1" {
		trustValueOnce.Do(func() {
			fmt.Fprintf(trustValueOut, "boxer: warning: BOXER_TRUST=%q approves nothing: only 1 does\n", v)
		})
	}
}

// TrustState is what `boxer trust` reports about a worktree's configuration.
type TrustState struct {
	Config   config.Config // as the files wrote it, which is what `boxer trust` approves
	Held     []string      // keys that differ from the operator's and need approval; empty means none
	Approved bool          // this exact configuration was approved, or BOXER_TRUST=1
	// Proposed is each held key's value as approval applies it, as JSON, with each host variable a
	// devcontainer ${localEnv:NAME} would copy in written as that reference rather than its value.
	// localEnv itself is listed by name in Config.LocalEnv.
	Proposed map[string]string
}

// CheckTrust loads a worktree's configuration and says which of its keys need approval. What it
// shows and what `boxer trust` approves come from one read of the files (config.LoadPair).
func CheckTrust(worktree, repo string) (TrustState, error) {
	warnTrustValue()
	cfg, shown, err := config.LoadPair(worktree, repo)
	if err != nil {
		return TrustState{}, err
	}
	op, err := config.LoadOperator()
	if err != nil {
		return TrustState{}, err
	}
	_, held := cfg.SafeFallback(op)
	st := TrustState{Config: cfg, Held: held, Proposed: map[string]string{},
		Approved: os.Getenv(trustAllEnv) == "1" || trusted(worktree, cfg.HostDigest())}
	// A ${localEnv} the file resolved is the host's value, which is not printed; its reference is,
	// where the value will go.
	if shown != nil {
		for _, k := range held {
			if v := shown.Proposed(k); v != "" {
				st.Proposed[k] = v
			}
		}
	}
	return st, nil
}

// LoadTrusted is config.Load with the trust step applied. Code in the guest can rewrite the
// repository's boxer.toml and devcontainer.json, which boxer reads on the host; a key from those
// files that reaches the host is not used until `boxer trust` approves the configuration, and keeps
// the operator's value meanwhile (config.LoadOperator: defaults, the user's boxer.toml, BOXER_*).
// Every reader that acts on the configuration goes through here, its error paths included: a hook
// that decides from an unapproved configuration because scope resolution failed is the same hole.
// It returns the configuration to use and, when keys were held back, a warning naming them.
func LoadTrusted(worktree, repo string) (config.Config, string, error) {
	warnTrustValue()
	cfg, err := config.Load(worktree, repo)
	if err != nil {
		return cfg, "", err
	}
	op, err := config.LoadOperator()
	if err != nil {
		return cfg, "", err
	}
	fb, held := cfg.SafeFallback(op)
	// A configuration that only tightens the sandbox changes nothing here, so it is never held
	// back: it cannot be used against the host.
	if len(held) == 0 || os.Getenv(trustAllEnv) == "1" || trusted(worktree, cfg.HostDigest()) {
		return cfg, "", nil
	}
	// A ${localEnv:NAME} was resolved when the file was read, into whatever string used it: env,
	// setup, an image name. Read the files again as if the host had none of those variables, so
	// each takes the default the file itself gives, which is the guest's own text.
	shown := slices.Clone(held)
	if i := slices.Index(held, "localEnv"); i >= 0 {
		bare, err := config.LoadWithoutHostEnv(worktree, repo)
		if err != nil {
			return bare, "", err
		}
		fb, _ = bare.SafeFallback(op)
		shown[i] = "devcontainer ${localEnv} of " + strings.Join(cfg.LocalEnv, ", ")
	}
	// doctor says where each value came from, and a held-back value did not come from the file
	// that set it.
	fb.Sources = maps.Clone(fb.Sources)
	for _, k := range held {
		top, _, _ := strings.Cut(k, ".")
		if _, ok := fb.Sources[top]; ok {
			fb.Sources[top] = "held back; boxer trust"
		}
	}
	// The sandbox must still run. docker and podman refuse "allowlist", so a network held back to
	// it there is "off" instead, which is narrower still.
	if fb.Network.Mode == "allowlist" && cfg.Network.Mode != "allowlist" {
		if b, err := vm.Default(fb.Backend); err == nil && !vm.CapsOf(b).Allowlist {
			fb.Network.Mode = "off"
		}
	}
	// A held-back backend falls back to the operator's, which may not be installed: a docker-only
	// host whose repository says backend = "docker". Say that approval is the fix, rather than let
	// the backend's own error send the reader off to install smolvm. The reader is often an agent
	// (`boxer run`, MCP, the library), and boxer refuses approval from an agent's command line, so
	// the fix names the person who can give it.
	if fb.Backend != cfg.Backend {
		if b, err := vm.Default(fb.Backend); err == nil && !vm.Installed(b) {
			return fb, "", &Error{Cause: "UNTRUSTED_CONFIG", Scope: scope.Scope{Root: worktree},
				Fix: "ask the person running boxer to run: boxer trust (an agent cannot approve the configuration)",
				Reason: fmt.Sprintf("this worktree's configuration sets backend = %q, which is held back until the person running boxer "+
					"approves it, and %s, the backend boxer uses meanwhile, is not installed", cfg.Backend, fb.Backend)}
		}
	}
	warning := "this worktree's configuration sets keys that reach the host or loosen the sandbox (" + strings.Join(shown, "; ") +
		"); they are held back until the person running boxer approves this configuration with `boxer trust`. " +
		"The sandbox still runs, no weaker than the operator's own settings."
	return fb, warning, nil
}
