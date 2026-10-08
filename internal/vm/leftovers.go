package vm

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// What smolvm leaves on disk when it is stopped partway: a machine directory for a machine it
// never recorded, and a staging directory per interrupted `pack create`, empty or holding a
// half-pulled image. Neither is listed anywhere, so nothing but boxer will ever remove them, and
// boxer removes only what is plainly abandoned: a directory whose machine name is a boxer scope
// key, or a staging directory while no `pack create` is running.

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

// removeMachineDir removes the directory smolvm kept for the boxer machine name, after ending any
// boot process still running from it. Only for a machine smolvm no longer lists.
func removeMachineDir(base, name string) bool {
	dir, ok := machineDirs(base)[name]
	if base == "" || !ok || !scopeName.MatchString(name) {
		return false
	}
	endBootProcesses(dir)
	return os.RemoveAll(dir) == nil
}

// endBootProcesses ends the smolvm `_boot-vm` processes booting the machine in dir, whatever
// their parent. The boot config path ends the command line, and may contain spaces.
func endBootProcesses(dir string) {
	ps, err := listProcesses()
	if err != nil {
		return
	}
	cfg := " " + filepath.Join(dir, "boot-config.json")
	for _, line := range strings.Split(string(ps), "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, " _boot-vm ") || !strings.HasSuffix(line, cfg) {
			continue
		}
		pidText, _, _ := strings.Cut(line, " ")
		if pid, err := strconv.Atoi(pidText); err == nil && pid > 1 {
			_ = endProcess(pid)
		}
	}
}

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

// removeStaging removes the staging directories in dirs, with what is in them, unless a `pack
// create` is running anywhere on the host: a live one stages its image there. One that is not
// running left them for good, empty or holding a half-pulled image (71 MB, on a host where an
// image cache was interrupted before boxer stopped the pack properly).
// It returns what it removed, or with dry set would remove, for gc to report.
func removeStaging(dirs []string, dry bool) []string {
	if len(dirs) == 0 {
		return nil
	}
	if ps, err := listProcesses(); err != nil || strings.Contains(string(ps), " pack create ") {
		return nil
	}
	var out []string
	for _, d := range dirs {
		if dry || os.RemoveAll(d) == nil {
			out = append(out, filepath.Base(d)+" (a pack staging directory no pack create is using)")
		}
	}
	return out
}
