package box

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"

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

// trusted reports whether digest is the host-affecting configuration last approved for worktree, or one
// approved for the whole repository that this worktree may inherit.
func trusted(worktree, digest string) bool {
	if worktree == "" {
		return false
	}
	b, _ := os.ReadFile(trustPath(worktree))
	// An inherited approval names the directory it was for: another worktree made at the same path later
	// may hold someone else's code. A person's own is the digest alone.
	if had, dir, inherited := strings.Cut(strings.TrimSpace(string(b)), " "); had == digest && (!inherited || dir == dirID(worktree)) {
		return true
	}
	g, err := scope.Detect(worktree)
	if err != nil || g.CommonDir == "" {
		return false
	}
	approved, _ := os.ReadFile(repoTrustPath(g.CommonDir))
	// Merged code is the person's own. A pull request checked out to look at is not, and would be given
	// the secrets and mounts that were approved for theirs.
	if !slices.Contains(strings.Fields(string(approved)), digest) || !merged(worktree) {
		return false
	}
	// Recorded, because the worktree's own commits are not merged and it stays the same worktree.
	return Trust(worktree, digest+" "+dirID(worktree)) == nil
}

// dirID names the directory now at a path, and not one made there later. The inode alone would not do:
// ext4 gives a new directory the number of one just deleted.
func dirID(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	sys := st.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d %s %s", sys.Ino, born(path, sys), path)
}

func repoTrustPath(commonDir string) string {
	sum := sha256.Sum256([]byte(commonDir))
	return filepath.Join(stateRoot(), "trust", "repo-"+hex.EncodeToString(sum[:8]))
}

// TrustRepo records digest as approved for the repository's other worktrees too, those there are and
// those made later, where they start from merged code.
func TrustRepo(commonDir, digest string) error {
	p := repoTrustPath(commonDir)
	b, _ := os.ReadFile(p)
	had := strings.Fields(string(b))
	if slices.Contains(had, digest) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(strings.Join(append(had, digest), "\n")+"\n"), 0o644)
}

// ExtendTrust gives the worktree to, which boxer made from a commit of from's repository, the approval
// from has, when to's configuration is the approved one.
func ExtendTrust(from, to string) error {
	g, err := scope.Detect(from)
	if err != nil {
		return err
	}
	if f := readFloor(from); !reflect.DeepEqual(f, config.Floor{}) {
		if err := writeFloor(to, f); err != nil {
			return err
		}
	}
	a, err := CheckTrust(from, g.RepoRoot())
	if err != nil {
		return err
	}
	b, err := CheckTrust(to, g.RepoRoot())
	if err != nil || !a.Approved || a.Config.HostDigest() != b.Config.HostDigest() {
		return err
	}
	return Trust(to, b.Config.HostDigest()+" "+dirID(to))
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
	all := os.Getenv(trustAllEnv) == "1"
	st := TrustState{Config: cfg, Held: held, Proposed: map[string]string{}, Approved: all || trusted(worktree, cfg.HostDigest())}
	if _, lost := readFloor(worktree).Hold(cfg); len(lost) > 0 {
		st.Approved = all
		for _, k := range lost {
			if !slices.Contains(held, k) {
				held = append(held, k)
			}
		}
		st.Held = held
	}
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

// HeldFix is the fix for a hint that would have the reader add to boxer.toml what the repository's
// configuration already says and boxer holds back, or "" when that is not so. has reports whether that
// configuration settles the hint.
func (e *Env) HeldFix(key string, has func(config.Config) bool) string {
	if e.HeldBack == "" {
		return ""
	}
	st, err := CheckTrust(e.Git.Toplevel, e.Git.RepoRoot())
	if err != nil || st.Approved || !slices.Contains(st.Held, key) || !has(st.Config) {
		return ""
	}
	recreate := ", then: boxer up --recreate"
	if key == "passthrough" {
		recreate = "" // read on every command, not when the sandbox is made
	}
	return "ask the person running boxer to run: boxer trust --repo" + recreate +
		" (this repository's configuration already sets " + key + " for this, and boxer holds it back until they approve it)"
}

// LoadTrusted is config.Load with the trust step applied. Code in the guest can rewrite the
// repository's boxer.toml and devcontainer.json, which boxer reads on the host; a key from those
// files that reaches the host is not used until `boxer trust` approves the configuration, and keeps
// the operator's value meanwhile (config.LoadOperator: defaults, the user's boxer.toml, BOXER_*).
// Every reader that acts on the configuration goes through here, its error paths included: a hook
// that decides from an unapproved configuration because scope resolution failed is the same hole.
// It returns the configuration to use and, when keys were held back, a warning naming them.
func LoadTrusted(worktree, repo string) (config.Config, string, error) {
	cfg, files, warning, err := loadApproved(worktree, repo)
	if worktree == "" || os.Getenv(trustAllEnv) == "1" || err != nil {
		return cfg, warning, err
	}
	was := readFloor(worktree)
	held, lost := was.Hold(cfg)
	if now := was.Raise(files); !reflect.DeepEqual(now, was) {
		// Without the record this is what it was before there was one, and there is nothing to refuse yet.
		_ = writeFloor(worktree, now)
	}
	if len(lost) == 0 {
		return cfg, warning, nil
	}
	held.Sources = maps.Clone(held.Sources)
	for _, k := range lost {
		top, _, _ := strings.Cut(k, ".")
		held.Sources[top] = "kept from before; boxer trust"
	}
	if warning != "" {
		warning += ". "
	}
	return held, warning + "this worktree's configuration is less strict than it was (" + strings.Join(lost, ", ") +
		"): boxer.toml was changed or removed, or another commit was checked out. boxer keeps the stricter settings until the person " +
		"running boxer approves the change with `boxer trust`", nil
}

// floorPath holds the strictest a worktree's own files have been (config.Floor), where the sandbox cannot
// write it.
func floorPath(worktree string) string {
	return filepath.Join(stateRoot(), "floor", filepath.Base(trustPath(worktree)))
}

// readFloor is nothing for another worktree made later at the same path.
func readFloor(worktree string) (f config.Floor) {
	if worktree == "" {
		return f
	}
	b, _ := os.ReadFile(floorPath(worktree))
	had, dir, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	if had != "" && dir == dirID(worktree) {
		_ = json.Unmarshal([]byte(had), &f)
	}
	return f
}

func writeFloor(worktree string, f config.Floor) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	p := floorPath(worktree)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	// No space in it: that is where the directory begins, for readFloor and for the sweep.
	return writeAtomic(p, []byte(strings.ReplaceAll(string(b), " ", `\u0020`)+" "+dirID(worktree)), 0o644)
}

// AcceptFloor takes the configuration a person has just approved as what its next change is measured by.
func AcceptFloor(worktree string, cfg config.Config) error {
	return writeFloor(worktree, config.Floor{}.Raise(cfg))
}

// loadApproved is LoadTrusted by the operator's settings and the person's approvals alone. files is the
// configuration as the files have it, before anything was held back.
func loadApproved(worktree, repo string) (cfg, files config.Config, warning string, err error) {
	warnTrustValue()
	cfg, err = config.Load(worktree, repo)
	if err != nil {
		return cfg, cfg, "", err
	}
	op, err := config.LoadOperator()
	if err != nil {
		return cfg, cfg, "", err
	}
	fb, held := cfg.SafeFallback(op)
	// A configuration that only tightens the sandbox changes nothing here, so it is never held
	// back: it cannot be used against the host.
	if len(held) == 0 || os.Getenv(trustAllEnv) == "1" || trusted(worktree, cfg.HostDigest()) {
		return cfg, cfg, "", nil
	}
	// A ${localEnv:NAME} was resolved when the file was read, into whatever string used it: env,
	// setup, an image name. Read the files again as if the host had none of those variables, so
	// each takes the default the file itself gives, which is the guest's own text.
	shown := slices.Clone(held)
	if i := slices.Index(held, "localEnv"); i >= 0 {
		bare, err := config.LoadWithoutHostEnv(worktree, repo)
		if err != nil {
			return bare, bare, "", err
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
			return fb, cfg, "", &Error{Cause: "UNTRUSTED_CONFIG", Scope: scope.Scope{Root: worktree},
				Fix: "ask the person running boxer to run: boxer trust, or boxer trust --repo for every worktree cut from merged code (an agent cannot approve the configuration)",
				Reason: fmt.Sprintf("this worktree's configuration sets backend = %q, which is held back until the person running boxer "+
					"approves it, and %s, the backend boxer uses meanwhile, is not installed", cfg.Backend, fb.Backend)}
		}
	}
	warning = "this worktree's configuration sets keys that reach the host or loosen the sandbox (" + strings.Join(shown, "; ") +
		"); they are held back until the person running boxer approves this configuration with `boxer trust` (`--repo` covers new worktrees too). " +
		"The sandbox still runs, no weaker than the operator's own settings."
	return fb, cfg, warning, nil
}
