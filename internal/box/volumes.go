package box

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Volumes are the one piece of guest state boxer keeps on purpose. A sandbox is disposable, and
// that is right for everything a worktree can rebuild; a database's files are not in that
// category, and losing them to idle reclaim or `--recreate` makes a sandbox useless for anything
// that migrates and seeds. So `volumes = ["pgdata:/var/lib/postgresql/data"]` keeps a directory on
// the host per scope, mounts it read-write, and removes it only when the worktree itself is gone
// or someone asks with `boxer rm --volumes`.

// VolumeDir is where the named volumes of every scope live on the host.
func VolumeDir() string { return filepath.Join(stateRoot(), "volumes") }

// rootFile records which worktree a scope's volumes belong to, so the sweep can tell when it is
// gone without asking a backend that may no longer have the sandbox.
const rootFile = ".worktree"

// goneFile marks when a scope's worktree was first seen missing; volumeGrace is how long the
// volumes outlive that (tests shorten it).
const goneFile = ".worktree-gone"

var (
	VolumeGrace = 7 * 24 * time.Hour
	now         = time.Now
)

// volumeMounts creates the scope's volume directories and returns them as host:guest mounts.
func (e *Env) volumeMounts() ([]string, error) {
	if len(e.Cfg.Volumes) == 0 {
		return nil, nil
	}
	dir := filepath.Join(VolumeDir(), e.Scope.Key)
	var out []string
	for _, v := range e.Cfg.Volumes {
		name, guest, _ := strings.Cut(v, ":")
		host := filepath.Join(dir, name)
		if err := os.MkdirAll(host, 0o755); err != nil {
			return nil, err
		}
		out = append(out, host+":"+guest)
	}
	return out, os.WriteFile(filepath.Join(dir, rootFile), []byte(e.Scope.Root), 0o644)
}

// RemoveVolumes deletes every named volume of one scope.
func RemoveVolumes(key string) error {
	if key == "" || strings.ContainsAny(key, `/\`) {
		return nil
	}
	return os.RemoveAll(filepath.Join(VolumeDir(), key))
}

// OrphanVolumes lists the scopes whose volumes belong to a worktree that no longer exists. A
// scope without a record is left alone: boxer cannot prove whose it is, and a volume is exactly
// the thing not to guess about.
func OrphanVolumes() []string {
	ents, err := os.ReadDir(VolumeDir())
	if err != nil {
		return nil
	}
	var out []string
	for _, ent := range ents {
		b, err := os.ReadFile(filepath.Join(VolumeDir(), ent.Name(), rootFile))
		if err != nil || len(b) == 0 {
			continue
		}
		// Gone from here is not gone for good: a repository moved or renamed, or a worktree on a
		// drive that is not plugged in, reads exactly like a deleted one. Volumes hold data boxer
		// is meant to keep, so they go only once their worktree has been missing for a week.
		if missing, expired := missingFor(string(b), filepath.Join(VolumeDir(), ent.Name(), goneFile)); missing && expired {
			out = append(out, ent.Name())
		}
	}
	return out
}

// missingFor reports whether root is absent, and whether it has been for VolumeGrace since a sweep
// first found it so. mark is the file that remembers when; it goes when root comes back.
func missingFor(root, mark string) (missing, expired bool) {
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		_ = os.Remove(mark) // back again: a moved drive was plugged back in
		return false, false
	}
	if _, err := os.Stat(mark); os.IsNotExist(err) {
		_ = os.MkdirAll(filepath.Dir(mark), 0o755)
		_ = os.WriteFile(mark, nil, 0o644) // the first sweep that finds it missing
	}
	st, err := os.Stat(mark)
	return true, err == nil && now().Sub(st.ModTime()) >= VolumeGrace
}

// removableDirs are where systems mount drives and network shares.
var removableDirs = []string{"/Volumes/", "/mnt/", "/media/", "/run/media/"}

// WorktreeMissing reports whether the scope's worktree is absent, and whether its sandbox may go.
// A path missing from a directory that is still there was deleted. When the directory around it is
// missing as well, or it is where drives are mounted, the drive may only be unplugged, and the
// sandbox is kept for as long as the volumes are. An error other than absence is not a deletion.
func WorktreeMissing(key, root string) (missing, reclaim bool) {
	mark := filepath.Join(stateRoot(), "gone", key)
	missing, expired := missingFor(root, mark)
	if !missing || expired {
		return missing, expired
	}
	if _, err := os.Stat(filepath.Dir(root)); err != nil {
		return true, false
	}
	for _, d := range removableDirs {
		if strings.HasPrefix(root, d) {
			return true, false
		}
	}
	return true, true
}
