package vm_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// noProcesses is a process table with nothing in it, so a sweep's "is a pack create running"
// check is not answered by other tests' fakes running alongside.
func noProcesses(t *testing.T, ended *[]int) {
	t.Helper()
	t.Cleanup(vm.SwapProcessesForTest(func() ([]byte, error) { return nil, nil },
		func(pid int) error { *ended = append(*ended, pid); return nil }))
}

func machineDir(t *testing.T, vms, dir, name string) string {
	t.Helper()
	p := filepath.Join(vms, dir)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "name"), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// A create ended by a signal deletes what it half made, its directory included, which smolvm
// left behind for a machine it never listed, and says it was interrupted.
func TestAnInterruptedCreateLeavesNoMachineDirectory(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	var ended []int
	noProcesses(t, &ended)
	t.Setenv("FAKE_PACK_VMS", vms)
	t.Setenv("FAKE_CREATE_SLEEP", "5")
	done := make(chan error, 1)
	go func() { done <- c.Create(vm.CreateSpec{Name: "sb-0123456789ab", Image: "alpine"}) }()
	for i := 0; ; i++ {
		if m, _ := filepath.Glob(filepath.Join(vms, "*", "name")); len(m) > 0 {
			break
		}
		if i > 200 {
			t.Fatal("the fake never made its machine directory")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := <-done
	var intr *vm.Interrupted
	if !errors.As(err, &intr) || intr.Signal != syscall.SIGTERM {
		t.Fatalf("want an interruption, got %v", err)
	}
	if left, _ := os.ReadDir(vms); len(left) != 0 {
		t.Fatalf("the half-made machine's directory is still there: %v", left)
	}
}

// Deleting a sandbox removes a directory smolvm kept for it without listing it, and ends a boot
// process running from it. Another name's directory, and a name that is not boxer's, are kept.
func TestDeleteRemovesTheMachineDirectorySmolvmLeft(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	mine := machineDir(t, vms, "aaaa", "sb-0123456789ab")
	other := machineDir(t, vms, "bbbb", "sb-ba9876543210")
	foreign := machineDir(t, vms, "cccc", "someone-elses")
	ps := "  77 1 /x/smolvm-bin _boot-vm " + filepath.Join(mine, "boot-config.json") + "\n" +
		"  78 1 /x/smolvm-bin _boot-vm " + filepath.Join(other, "boot-config.json") + "\n"
	var ended []int
	t.Cleanup(vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(pid int) error { ended = append(ended, pid); return nil }))
	for _, name := range []string{"sb-0123456789ab", "someone-elses"} {
		if err := c.Delete(name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(mine); !os.IsNotExist(err) {
		t.Fatalf("the left directory is still there: %v", err)
	}
	for _, keep := range []string{other, foreign} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s was removed: %v", keep, err)
		}
	}
	if len(ended) != 1 || ended[0] != 77 {
		t.Fatalf("ended %v, want only the boot process of the deleted machine", ended)
	}
}

// The sweep takes a boxer machine directory that smolvm has not listed for an hour. A recent one
// may be a create in flight, a listed one is a machine, and another name is not boxer's.
func TestUnlistedMachineDirectoriesAreReclaimed(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	var ended []int
	noProcesses(t, &ended)
	if err := c.Create(vm.CreateSpec{Name: "sb-111111111111", Image: "alpine"}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	dirs := map[string]bool{ // directory -> whether it should survive
		machineDir(t, vms, "stale", "sb-0123456789ab"):    false,
		machineDir(t, vms, "fresh", "sb-ba9876543210"):    true,
		machineDir(t, vms, "listed", "sb-111111111111"):   true,
		machineDir(t, vms, "foreign", "not-a-boxer-name"): true,
	}
	for d := range dirs {
		if !strings.HasSuffix(d, "fresh") {
			if err := os.Chtimes(filepath.Join(d, "name"), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := c.ReclaimPackMachines(false)
	if len(got) != 1 || !strings.HasPrefix(got[0], "sb-0123456789ab") {
		t.Fatalf("reclaimed %v", got)
	}
	for d, keep := range dirs {
		if _, err := os.Stat(d); (err == nil) != keep {
			t.Errorf("%s: present=%v, want %v", d, err == nil, keep)
		}
	}
}

// A pack that failed or was interrupted removes the staging directory smolvm made for it, and the
// sweep removes ones over an hour old, a half-pulled image in them included. Nothing is touched
// while a pack create is running.
func TestPackStagingIsRemoved(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	cache := filepath.Dir(vms)
	t.Setenv("FAKE_PACK_VMS", vms)
	ps := ""
	t.Cleanup(vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(int) error { return nil }))
	vmtest.FailVerb(t, "pack create", "image pull failed")
	if _, err := c.Pack("alpine", filepath.Join(t.TempDir(), "p")); err == nil {
		t.Fatal("the pack should have failed")
	}
	if left, _ := filepath.Glob(filepath.Join(cache, "pack-staging-*")); len(left) != 0 {
		t.Fatalf("the failed pack's staging directory is still there: %v", left)
	}
	old := time.Now().Add(-2 * time.Hour)
	mk := func(name string, full, aged bool) string {
		d := filepath.Join(cache, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if full {
			if err := os.WriteFile(filepath.Join(d, "layer"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if aged {
			if err := os.Chtimes(d, old, old); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	stale, fresh, full := mk("pack-staging-old", false, true), mk("pack-staging-new", false, false), mk("pack-staging-full", true, true)
	ps = "  9 1 smolvm pack create -I node -o /x\n"
	c.ReclaimPackMachines(false)
	if _, err := os.Stat(stale); err != nil {
		t.Fatal("a staging directory was removed while a pack create was running")
	}
	ps = ""
	if dry := strings.Join(c.ReclaimPackMachines(true), "\n"); !strings.Contains(dry, "pack-staging-old") {
		t.Fatalf("gc --dry-run must name the stale staging directory: %q", dry)
	}
	if got := strings.Join(c.ReclaimPackMachines(false), "\n"); !strings.Contains(got, "pack-staging-full") {
		t.Fatalf("gc must say what it removed: %q", got)
	}
	// A stale one holding a half-pulled image goes too: no pack create is running to finish it.
	for d, keep := range map[string]bool{stale: false, fresh: true, full: false} {
		if _, err := os.Stat(d); (err == nil) != keep {
			t.Errorf("%s: present=%v, want %v", d, err == nil, keep)
		}
	}
}

// smolvm's `machine delete` of a machine in state `created` removes its directory and can leave its
// boot process running, holding the forwarded host ports, so the next sandbox failed to start.
// The process is found by where its boot config was, which smolvm names from the machine's name,
// and only when it is smolvm's own: another program naming the same path is left alone.
func TestDeleteEndsTheBootProcessOfAMachineWhoseDirectoryIsGone(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	sum := sha256.Sum256([]byte("sb-0123456789ab"))
	cfg := filepath.Join(vms, hex.EncodeToString(sum[:8]), "boot-config.json")
	ps := "  77 1 /x/.smolvm/smolvm-bin _boot-vm " + cfg + "\n" +
		"  78 1 /usr/bin/python3 _boot-vm " + cfg + "\n" +
		"  79 1 /x/.smolvm/smolvm-bin _boot-vm " + filepath.Join(vms, "ffff", "boot-config.json") + "\n"
	var ended []int
	t.Cleanup(vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(pid int) error { ended = append(ended, pid); return nil }))
	if err := c.Delete("sb-0123456789ab"); err != nil { // absent to smolvm too, as after a `down`
		t.Fatal(err)
	}
	if len(ended) != 1 || ended[0] != 77 {
		t.Fatalf("ended %v, want only smolvm's boot process of the deleted machine", ended)
	}
}

// Whether a `pack create` is running is asked of smolvm's processes only: an editor, or a grep,
// whose arguments say "pack create" once kept every staging directory for good.
func TestOnlySmolvmsPackCreateKeepsTheStaging(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	stale := filepath.Join(filepath.Dir(vms), "pack-staging-old")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	ps := "  9 1 /usr/bin/grep pack create notes.txt\n"
	t.Cleanup(vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(int) error { return nil }))
	c.ReclaimPackMachines(false)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("another program's arguments kept the staging directory: %v", err)
	}
}

// An interrupted smolvm that does not end on the signal is killed after a grace period, or at
// once on a second signal, rather than waited on for ever. What it left is cleaned up after it as
// for any interrupted create.
func TestAnInterruptedCLIThatIgnoresTheSignalIsEnded(t *testing.T) {
	keep := make(chan os.Signal, 2)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	for _, second := range []bool{false, true} {
		c, log := vmtest.Install(t)
		t.Setenv("FAKE_IGNORE_SIGNALS", "1")
		t.Setenv("FAKE_CREATE_SLEEP", "4")
		done := make(chan error, 1)
		go func() { done <- c.Create(vm.CreateSpec{Name: "sb-0123456789ab", Image: "alpine"}) }()
		for i := 0; ; i++ {
			if b, _ := os.ReadFile(log); strings.Contains(string(b), "machine create") {
				break
			}
			if i > 3000 {
				t.Fatal("the create never started")
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond) // past the fake's trap
		began := time.Now()
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		limit := vm.KillAfter + time.Second
		if second {
			time.Sleep(100 * time.Millisecond)
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			limit = time.Second
		}
		var intr *vm.Interrupted
		if err := <-done; !errors.As(err, &intr) {
			t.Fatalf("want an interruption, got %v", err)
		}
		if took := time.Since(began); took > limit {
			t.Fatalf("second signal %v: the create was waited on for %s", second, took)
		}
	}
}

// An interrupted create removes what it made even when smolvm's store is busy for its first
// deletes, and ends the boot process the half-made machine had, which held its forwarded host
// port. Its delete's failure was once dropped, and the machine stayed in `created` with the port
// held.
func TestAnInterruptedCreateIsRemovedThoughTheStoreIsBusy(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	t.Setenv("FAKE_PACK_VMS", vms)
	t.Setenv("FAKE_CREATE_SLEEP", "5")
	cfg := filepath.Join(vms, "m-sb-0123456789ab", "boot-config.json")
	ps := "  77 1 /x/smolvm-bin _boot-vm " + cfg + "\n"
	var ended []int
	t.Cleanup(vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(pid int) error { ended = append(ended, pid); ps = ""; return nil }))
	vmtest.LockVerb(t, "machine delete", 2)
	done := make(chan error, 1)
	go func() { done <- c.Create(vm.CreateSpec{Name: "sb-0123456789ab", Image: "alpine"}) }()
	for i := 0; ; i++ {
		if m, _ := filepath.Glob(filepath.Join(vms, "*", "name")); len(m) > 0 {
			break
		}
		if i > 200 {
			t.Fatal("the fake never made its machine directory")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var intr *vm.Interrupted
	if err := <-done; !errors.As(err, &intr) {
		t.Fatalf("want an interruption, got %v", err)
	}
	if left, _ := os.ReadDir(vms); len(left) != 0 {
		t.Fatalf("the half-made machine's directory is still there: %v", left)
	}
	if len(ended) != 1 || ended[0] != 77 {
		t.Fatalf("ended %v, want the half-made machine's boot process", ended)
	}
}

// smolvm ended by the same Ctrl-C as boxer, and reaped before boxer read the signal, is still an
// interrupted create: the half-made machine goes, rather than the failure being reported as a
// create that went wrong and the machine left.
func TestACreateEndedBeforeItsSignalIsReadIsInterrupted(t *testing.T) {
	keep := make(chan os.Signal, 4)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	var ended []int
	noProcesses(t, &ended)
	t.Setenv("FAKE_PACK_VMS", vms)
	t.Setenv("FAKE_CREATE_SIGNAL_PARENT", "1")
	// The fake's signal comes from a process it starts, which a loaded host schedules late. The
	// wait ends at the signal, so a wide grace costs nothing when the code is right.
	defer func(d time.Duration) { vm.SignalGrace = d }(vm.SignalGrace)
	vm.SignalGrace = 10 * time.Second
	for i := 0; i < 10; i++ {
		err := c.Create(vm.CreateSpec{Name: "sb-0123456789ab", Image: "alpine"})
		var intr *vm.Interrupted
		if !errors.As(err, &intr) {
			t.Fatalf("attempt %d: want an interruption, got %v", i, err)
		}
		if left, _ := os.ReadDir(vms); len(left) != 0 {
			t.Fatalf("attempt %d: the half-made machine's directory is still there: %v", i, left)
		}
	}
}

// A start that fails because the machine's own boot process, orphaned by an interrupted create or
// start, still holds its ports ends that process and starts again. A running machine's boot
// process is never touched.
func TestAStartTakesOverFromAnOrphanedBootProcess(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	t.Setenv("FAKE_PACK_VMS", vms)
	if err := c.Create(vm.CreateSpec{Name: "sb-0123456789ab", Image: "alpine"}); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(vms, "m-sb-0123456789ab", "boot-config.json")
	ps := "  77 1 /x/smolvm-bin _boot-vm " + cfg + "\n"
	var ended []int
	t.Cleanup(vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(pid int) error { ended = append(ended, pid); ps = ""; return nil }))
	vmtest.LockVerb(t, "machine start", 1) // the start that finds the port taken
	if err := c.Start("sb-0123456789ab"); err != nil {
		t.Fatalf("the start did not take over: %v", err)
	}
	if len(ended) != 1 || ended[0] != 77 {
		t.Fatalf("ended %v, want the orphaned boot process", ended)
	}
	vmtest.LockVerb(t, "machine start", 1)
	ps = "  78 1 /x/smolvm-bin _boot-vm " + cfg + "\n"
	ended = nil
	if err := c.Start("sb-0123456789ab"); err == nil {
		t.Fatal("a running machine's failed start was retried")
	}
	if len(ended) != 0 {
		t.Fatalf("a running machine's boot process was ended: %v", ended)
	}
}

// A boot process that does not exit on SIGTERM is killed once the wait runs out: it holds the
// machine's ports for as long as it lives.
func TestABootProcessThatOutlivesItsSignalIsKilled(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	sum := sha256.Sum256([]byte("sb-0123456789ab"))
	cfg := filepath.Join(vms, hex.EncodeToString(sum[:8]), "boot-config.json")
	ps := "  77 1 /x/smolvm-bin _boot-vm " + cfg + "\n"
	var ended, killed []int
	t.Cleanup(vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(pid int) error { ended = append(ended, pid); return nil }))
	t.Cleanup(vm.SwapKillForTest(func(pid int) error { killed = append(killed, pid); ps = ""; return nil }, 100*time.Millisecond))
	if err := c.Delete("sb-0123456789ab"); err != nil {
		t.Fatal(err)
	}
	if len(ended) != 1 || len(killed) != 1 || killed[0] != 77 {
		t.Fatalf("ended %v, killed %v; want 77 ended and then killed", ended, killed)
	}
}
