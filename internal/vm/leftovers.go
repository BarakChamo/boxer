package vm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// What smolvm leaves behind when it is stopped partway, and what boxer removes of it:
//
//   - a machine directory for a boxer machine smolvm does not list (a create ended partway), once
//     it has gone unlisted for unlistedAfter, or at once when boxer deletes that machine itself;
//   - a `_boot-vm` process of the smolvm binary whose boot config lies in such a directory, or in
//     the directory of a boxer machine boxer is deleting, whether or not the directory is still
//     there (smolvm's `machine delete` of a machine in state `created` left one running, holding its
//     forwarded host ports);
//   - a pack staging directory, empty or holding a half-pulled image, while no `pack create` runs;
//   - the disk seed of a pack boxer has deleted (RemoveSeed).
//
// None of it is listed anywhere, so nothing but boxer will ever remove it, and boxer removes only
// what is plainly abandoned and plainly its own: the machine name is a boxer scope key, and the
// process is smolvm's.

// scopeName is a boxer sandbox's machine name: a scope key, or a fork child of one.
var scopeName = regexp.MustCompile(`^sb-[0-9a-f]{12}(-f[0-9]+)?$`)

// unlistedAfter is how long a boxer machine directory must have gone unlisted before the sweep
// takes it. A create records the machine within a second; an hour is room for any create in
// flight, by this boxer or another one with different state.
const unlistedAfter = time.Hour

// machineDirs maps each machine name smolvm has a directory for under base to that directory.
func machineDirs(base string) map[string]string {
	files, _ := filepath.Glob(filepath.Join(base, "*", "name"))
	out := map[string]string{}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			out[strings.TrimSpace(string(b))] = filepath.Dir(f)
		}
	}
	return out
}

// machineDirName is the directory smolvm keeps a machine's disks in, under its vms directory: the
// first 16 hex digits of the SHA-256 of the machine's name (smolvm 1.16). Knowing it lets a boot
// process be found after the directory, and the `name` file in it, are gone.
func machineDirName(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:8])
}

// removeMachineDir ends any boot process still running for the boxer machine name and removes the
// directory smolvm kept for it. Only for a machine smolvm no longer lists. It reports whether there
// was a directory to remove.
func removeMachineDir(base, name string) bool {
	if base == "" || !scopeName.MatchString(name) {
		return false
	}
	dir := machineDir(base, name)
	endBootProcesses(dir)
	if _, err := os.Stat(dir); err != nil {
		return false
	}
	return os.RemoveAll(dir) == nil
}

// smolvmProcess splits a line of the process table ("pid ppid command") whose program is the
// smolvm binary itself: smolvm-bin, which smolvm's wrapper script execs, or the binary boxer is
// configured to run. Any other program's line, whatever its arguments say, is not smolvm's.
func smolvmProcess(line string) (pid, ppid int, args string, ok bool) {
	f := strings.Fields(line)
	if len(f) < 3 {
		return 0, 0, "", false
	}
	if bin := filepath.Base(f[2]); bin != "smolvm-bin" && bin != filepath.Base(New().Bin) {
		return 0, 0, "", false
	}
	pid, err := strconv.Atoi(f[0])
	ppid, perr := strconv.Atoi(f[1])
	if err != nil || perr != nil || pid <= 1 {
		return 0, 0, "", false
	}
	_, args, _ = strings.Cut(strings.TrimSpace(line), f[2])
	return pid, ppid, args + " ", true
}

// bootProcess returns the pid, parent and boot config of a smolvm `_boot-vm` process-table line.
// The boot config path ends the command line, and may contain spaces.
func bootProcess(line string) (pid, ppid int, cfg string, ok bool) {
	pid, ppid, args, ok := smolvmProcess(line)
	if _, cfg, found := strings.Cut(args, " _boot-vm "); ok && found {
		return pid, ppid, strings.TrimSpace(cfg), true
	}
	return 0, 0, "", false
}

// endBootProcesses ends the smolvm `_boot-vm` processes booting the machine in dir, whatever
// their parent, and reports how many there were. It waits for them to exit and kills any still
// there after bootExitWait: one holds the machine's forwarded host ports until it is gone, and a
// create or start right after found them taken.
func endBootProcesses(dir string) int {
	booting := func() []int {
		ps, err := listProcesses()
		if err != nil {
			return nil
		}
		var pids []int
		for _, line := range strings.Split(string(ps), "\n") {
			if pid, _, cfg, ok := bootProcess(line); ok && cfg == filepath.Join(dir, "boot-config.json") {
				pids = append(pids, pid)
			}
		}
		return pids
	}
	pids := booting()
	for _, pid := range pids {
		_ = endProcess(pid)
	}
	// The table is read again each time, by pid and boot config together, so a pid another
	// process took over meanwhile is never signalled.
	for deadline := time.Now().Add(bootExitWait); len(pids) > 0; time.Sleep(50 * time.Millisecond) {
		left := booting()
		if len(left) == 0 {
			break
		}
		if !time.Now().Before(deadline) {
			for _, pid := range left {
				_ = killProcess(pid)
			}
			break
		}
	}
	return len(pids)
}

// bootExitWait is how long an ended boot process is given to exit before it is killed.
var bootExitWait = 3 * time.Second

// reclaimUnlistedMachines removes the directories of boxer machines smolvm does not list and has
// not touched for unlistedAfter: what a create ended partway leaves. A listing that fails reclaims
// nothing.
func (c Client) reclaimUnlistedMachines(now time.Time, dry bool) []string {
	ms, err := c.List()
	if err != nil {
		return nil
	}
	listed := map[string]bool{}
	for _, m := range ms {
		listed[m.Name] = true
	}
	base := smolvmMachinesDir()
	var out []string
	for name, dir := range machineDirs(base) {
		if listed[name] || !scopeName.MatchString(name) {
			continue
		}
		if st, err := os.Stat(filepath.Join(dir, "name")); err != nil || now.Sub(st.ModTime()) < unlistedAfter {
			continue
		}
		if dry {
			out = append(out, name+" (a machine directory smolvm does not list)")
			continue
		}
		if removeMachineDir(base, name) {
			out = append(out, name+" (a machine directory smolvm does not list)")
		}
	}
	return out
}

// packStaging lists smolvm's pack staging directories, which sit beside its machines.
func packStaging() []string {
	base := smolvmMachinesDir()
	if base == "" {
		return nil
	}
	dirs, _ := filepath.Glob(filepath.Join(filepath.Dir(base), "pack-staging-*"))
	return dirs
}

// newEntries is what after has that before did not.
func newEntries(before, after []string) []string {
	had := map[string]bool{}
	for _, d := range before {
		had[d] = true
	}
	var out []string
	for _, d := range after {
		if !had[d] {
			out = append(out, d)
		}
	}
	return out
}

// olderThan keeps the paths last modified more than age ago.
func olderThan(paths []string, age time.Duration) []string {
	var out []string
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > age {
			out = append(out, p)
		}
	}
	return out
}

// removeStaging removes the staging directories in dirs, with what is in them, unless smolvm's
// `pack create` is running anywhere on the host: a live one stages its image there. One that is not
// running left them for good, empty or holding a half-pulled image (71 MB, on a host where an
// image cache was interrupted before boxer stopped the pack properly).
// It returns what it removed, or with dry set would remove, for gc to report.
func removeStaging(dirs []string, dry bool) []string {
	if len(dirs) == 0 {
		return nil
	}
	ps, err := listProcesses()
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(ps), "\n") {
		if _, _, args, ok := smolvmProcess(line); ok && strings.Contains(args, " pack create ") {
			return nil
		}
	}
	var out []string
	for _, d := range dirs {
		if dry || os.RemoveAll(d) == nil {
			out = append(out, filepath.Base(d)+" (a pack staging directory no pack create is using)")
		}
	}
	return out
}

// SeedsDir is where smolvm keeps the ready-made disk of every pack a machine was created from, so
// that the next one clones it. `smolvm pack prune` leaves these alone (1.45).
func SeedsDir() string {
	base := smolvmMachinesDir()
	if base == "" {
		return ""
	}
	return filepath.Join(base, "_pack-storage-seeds")
}

// PackDigest is what smolvm names a pack's seed by: the SHA-256 of the pack file (1.45).
func PackDigest(pack string) string {
	f, err := os.Open(pack)
	if err != nil {
		return ""
	}
	defer f.Close() //nolint:errcheck // read only
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RemoveSeed removes the seeds smolvm made from the pack with this digest, and reports whether none
// is left. It takes the two locks a create takes, without waiting, and keeps a seed that a machine's
// disk is layered on. smolvm makes a seed again when it needs one.
func RemoveSeed(digest string) bool {
	seeds, _ := filepath.Glob(filepath.Join(SeedsDir(), "v2-"+digest+"-*"))
	gone := true
	for _, dir := range seeds {
		if strings.HasSuffix(dir, ".lock") {
			continue // empty, and removing one that a create waits on would let two hold it
		}
		gone = removeSeedDir(dir) && gone
	}
	return gone
}

func removeSeedDir(dir string) bool {
	for _, p := range []string{filepath.Join(filepath.Dir(dir), ".cache.lock"), dir + ".lock"} {
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			return false
		}
		defer f.Close() //nolint:errcheck // closing releases the flock
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return false
		}
	}
	// A cloned disk stands on its own. A qcow2 one names the file it is layered on in its first cluster.
	disks, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(dir)), "*", "*.qcow2"))
	for _, d := range disks {
		f, err := os.Open(d)
		if err != nil {
			return false
		}
		head, err := io.ReadAll(io.LimitReader(f, 64<<10))
		_ = f.Close()
		if err != nil || bytes.Contains(head, []byte(filepath.Base(dir))) {
			return false
		}
	}
	return os.RemoveAll(dir) == nil
}
