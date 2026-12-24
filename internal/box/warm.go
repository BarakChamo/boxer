package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/BarakChamo/boxer/internal/vm"
)

// A warm run is a command in a sandbox boxer has already provisioned, which is nearly every command
// an agent runs. Asking the backend about the machine first costs a CLI start of its own, a third of
// the whole on docker and nearly half on smolvm, to learn what the exec is about to say anyway. So the machine is remembered
// from the last time it was looked at, and a run whose configuration still matches it goes straight
// to the exec. When the backend answers that the machine is gone or stopped, nothing has run, and
// Run starts over the long way.

type warmRecord struct {
	Backend string     `json:"backend"`
	Machine vm.Machine `json:"machine"`
}

func warmPath(key string) string { return filepath.Join(stateRoot(), "warm", key) }

// rememberWarm records the machine a provisioning has just looked at.
func (e *Env) rememberWarm() {
	if e.seen == nil || !vm.CapsOf(e.VM).ExecRefuses {
		return
	}
	b, err := json.Marshal(warmRecord{e.VM.Name(), *e.seen})
	if err == nil && os.MkdirAll(filepath.Dir(warmPath(e.Scope.Key)), 0o755) == nil {
		_ = os.WriteFile(warmPath(e.Scope.Key), b, 0o600)
	}
}

// warm reports whether Run may go straight to the exec: the sandbox was provisioned with this
// configuration, and provisioning it again would do nothing. Anything in doubt says no.
func (e *Env) warm(o RunOpts) bool {
	if e.cold || e.retry || e.FromPack != "" || len(e.Cfg.Prep.Commands) > 0 || e.Cfg.URLs.Enabled ||
		!vm.CapsOf(e.VM).ExecRefuses || provisioned(e.Scope.Key) == "" || !provisionedSetup(e.Scope.Key, setupHash(e.Cfg)) {
		return false
	}
	// The runtime CLI is given a file as it is. Anything else is copied to it, and what was copied
	// to an exec that was refused is lost to the one that follows.
	switch in := o.Stdin.(type) {
	case nil, *os.File:
	case *strings.Reader:
		if in.Len() > 0 {
			return false
		}
	default:
		return false
	}
	b, err := os.ReadFile(warmPath(e.Scope.Key))
	var r warmRecord
	if err != nil || json.Unmarshal(b, &r) != nil || r.Backend != e.VM.Name() || r.Machine.Name != e.Scope.Key || len(e.Drift(r.Machine)) > 0 || e.replaced(r.Machine) {
		return false
	}
	e.seen = &r.Machine
	e.adoptRunningImage(r.Machine)
	return true
}

// refused reports whether a warm exec that failed with err ran nothing because the sandbox is not
// running. The backend is asked: a command that uses docker itself can print the same words.
func (e *Env) refused(err error) bool {
	if !vm.IsNotFound(err) && !vm.IsNotRunning(err) {
		return false
	}
	e.seen = nil
	_ = os.Remove(warmPath(e.Scope.Key))
	m, ok, serr := e.Exists()
	return serr == nil && (!ok || !m.Running())
}
