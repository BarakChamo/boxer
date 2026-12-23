package box

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// refusing is a backend whose exec refuses a machine that is not running, as docker's does, and
// which counts how often it is asked about one.
type refusing struct {
	*vmtest.Bare
	asked, ran int
	bare       bool // answers without the ExecRefuses promise
}

func (r *refusing) Declare() vm.Caps {
	c := r.Bare.Declare()
	c.ExecRefuses = !r.bare
	return c
}

func (r *refusing) Status(name string) (vm.Machine, bool, error) {
	r.asked++
	return r.Bare.Status(name)
}

func (r *refusing) Exec(o vm.ExecOpts, argv ...string) (int, error) {
	m, ok, _ := r.Bare.Status(o.Name)
	if !ok {
		return 1, &vm.Error{Verb: "exec", Code: 1, Stderr: "no such container", Kind: vm.ErrNotFound}
	}
	if !m.Running() {
		return 1, &vm.Error{Verb: "exec", Code: 1, Stderr: "is not running", Kind: vm.ErrNotRunning}
	}
	if slices.Contains(argv, "payload") {
		r.ran++
	}
	return r.Bare.Exec(o, argv...)
}

func warmEnv(t *testing.T) (*Env, *refusing) {
	t.Helper()
	e, _ := lifecycleEnv(t, "")
	r := &refusing{Bare: vmtest.NewBare()}
	e.VM = r
	return e, r
}

func payload(t *testing.T, e *Env) {
	t.Helper()
	// Each command an agent runs is a boxer of its own.
	e.cold, e.seen = false, nil
	if code, err := e.Run([]string{"payload"}, RunOpts{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}); err != nil || code != 0 {
		t.Fatalf("run: %d %v", code, err)
	}
}

// The second command in a provisioned sandbox goes straight to the exec.
func TestAWarmRunAsksTheBackendNothing(t *testing.T) {
	e, r := warmEnv(t)
	payload(t, e)
	payload(t, e) // sees the sandbox provisioned, and remembers it
	r.asked = 0
	payload(t, e)
	if r.asked != 0 || r.ran != 3 {
		t.Fatalf("asked %d times, ran %d", r.asked, r.ran)
	}
	// A backend that has not promised to refuse is asked first, as before.
	r.bare = true
	payload(t, e)
	if r.asked == 0 {
		t.Fatal("a warm run on a backend that does not refuse")
	}
}

// A sandbox stopped or deleted behind boxer's back costs a slow run, never a lost or a double one.
func TestAWarmRunRecoversWhenTheSandboxIsGone(t *testing.T) {
	for name, lose := range map[string]func(*refusing, string) error{
		"stopped": func(r *refusing, key string) error { return r.Stop(key) },
		"deleted": func(r *refusing, key string) error { return r.Delete(key) },
	} {
		t.Run(name, func(t *testing.T) {
			e, r := warmEnv(t)
			payload(t, e)
			payload(t, e)
			if err := lose(r, e.Scope.Key); err != nil {
				t.Fatal(err)
			}
			payload(t, e)
			if r.ran != 3 {
				t.Fatalf("ran %d times, want 3", r.ran)
			}
			if m, ok, _ := r.Bare.Status(e.Scope.Key); !ok || !m.Running() {
				t.Fatalf("the sandbox was not brought back: %+v", m)
			}
		})
	}
}

// What a warm run skips must have nothing to do: a changed setting, setup list or stdin that cannot
// be read twice takes the long way.
func TestAWarmRunGivesWayToAnythingItSkips(t *testing.T) {
	e, r := warmEnv(t)
	payload(t, e)
	payload(t, e)
	e.cold, e.seen = false, nil
	if !e.warm(RunOpts{}) {
		t.Fatal("not warm to begin with")
	}
	if e.warm(RunOpts{Stdin: strings.NewReader("data")}) || e.warm(RunOpts{Stdin: io.LimitReader(strings.NewReader(""), 1)}) {
		t.Error("warm with a stdin that a refused exec may have read")
	}
	old := e.Cfg
	e.Cfg.CPUs = 7
	if e.warm(RunOpts{}) {
		t.Error("warm though cpus changed, and the drift warning would be lost")
	}
	e.Cfg = old
	e.Cfg.Setup = []string{"echo new"}
	if e.warm(RunOpts{}) {
		t.Error("warm though the setup list changed")
	}
	e.Cfg = old
	e.Cfg.Prep.Commands = []string{"true"}
	if e.warm(RunOpts{}) {
		t.Error("warm though prep has to be checked")
	}
	e.Cfg = old
	r.asked = 0
	if err := e.Down(); err != nil {
		t.Fatal(err)
	}
	if e.warm(RunOpts{}) {
		t.Error("warm after down")
	}
}

// A name that fails to resolve for a moment is tried again; one that stays unresolved is recorded,
// so a later run can say the sandbox was made without it.
func TestAPassingResolverFailureDoesNotDropAHost(t *testing.T) {
	old := lookupHost
	t.Cleanup(func() { lookupHost = old })
	tries := 0
	lookupHost = func(_ context.Context, name string) ([]string, error) {
		if tries++; tries < 3 {
			return nil, &net.DNSError{Err: "server misbehaving", Name: name, IsTemporary: true}
		}
		return []string{"127.0.0.1"}, nil
	}
	e, _ := warmEnv(t)
	if got := e.resolvable([]string{"api.example.com"}); len(got) != 1 {
		t.Fatalf("dropped after %d tries: %v", tries, got)
	}
	lookupHost = func(context.Context, string) ([]string, error) { return nil, errors.New("no route to the resolver") }
	if got := e.resolvable([]string{"api.example.com"}); len(got) != 0 {
		t.Fatalf("kept a name that never resolved: %v", got)
	}
}

// smolvm prints its refusal on stderr before exiting. The person whose sandbox was stopped behind
// boxer's back sees the command's own output and not that line.
func TestAWarmRunHidesSmolvmsRefusal(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	run := func() (string, string) {
		t.Helper()
		e.cold, e.seen = false, nil
		var out, errs strings.Builder
		if code, err := e.Run([]string{"echo", "ran"}, RunOpts{Stdout: &out, Stderr: &errs}); err != nil || code != 0 {
			t.Fatalf("run: %d %v %s", code, err, errs.String())
		}
		return out.String(), errs.String()
	}
	run()
	run()
	for _, lose := range []func(string) error{e.VM.Stop, e.VM.Delete} {
		if err := lose(e.Scope.Key); err != nil {
			t.Fatal(err)
		}
		if out, errs := run(); out != "ran\n" || strings.Contains(errs, "Error:") {
			t.Fatalf("out %q, stderr %q", out, errs)
		}
		run()
	}
}
