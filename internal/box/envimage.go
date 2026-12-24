package box

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BarakChamo/boxer/internal/obs"
	"github.com/BarakChamo/boxer/internal/vm"
)

// A container runtime keeps what image_setup made the way it keeps everything: as an image. It is
// committed from the first sandbox that ran image_setup, and the next one is created from it, which is
// what an environment pack does on smolvm.

// envImageRepo is not under "boxer-", which are the tags of `build`.
const envImageRepo = "boxer_env"

// envImageRecord is the file that says this state directory committed a tag, and when it was last used.
func envImageRecord(bin, hash string) string {
	return filepath.Join(stateRoot(), "envimages", bin+"-"+hash)
}

// envImage is the committed environment for image: what to create from, "" when there is none yet, and
// its record, "" where none is kept.
func (e *Env) envImage(image string) (tag, record string) {
	c, ok := e.VM.(vm.Committer)
	// A `build` has its own cache of layers, and its image_setup lines belong in the Dockerfile.
	if !ok || image == "" || len(e.Cfg.ImageSetup) == 0 || e.Cfg.Build != "" || e.Inside() {
		return "", ""
	}
	id := c.ImageID(image)
	if id == "" {
		return "", ""
	}
	sum := sha256.Sum256([]byte(EnvKey(id, e.Cfg) + "\x00" + e.Cfg.User))
	hash := hex.EncodeToString(sum[:8])
	record = envImageRecord(e.VM.Name(), hash)
	if exists(record) && c.ImageID(envImageRepo+":"+hash) != "" {
		return envImageRepo + ":" + hash, record
	}
	return "", record
}

// ImageID is the id of the image this sandbox's filesystem is: the committed environment where there is
// one. "" on a backend that has no ids.
func (e *Env) ImageID() string {
	c, ok := e.VM.(vm.Committer)
	if !ok {
		return ""
	}
	image, _ := e.Image()
	if tag, _ := e.envImage(image); tag != "" {
		image = tag
	}
	return c.ImageID(image)
}

// commitEnv keeps the sandbox's filesystem, image_setup done, as an image.
func (e *Env) commitEnv(image string) {
	c, ok := e.VM.(vm.Committer)
	if !ok {
		return
	}
	tag, record := e.envImage(image)
	if tag != "" || record == "" || os.MkdirAll(filepath.Dir(record), 0o755) != nil {
		return
	}
	unlock, err := lockFile(record + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	if tag, _ := e.envImage(image); tag != "" { // committed while we waited
		return
	}
	start := time.Now()
	_, hash, _ := strings.Cut(filepath.Base(record), "-")
	tag = envImageRepo + ":" + hash
	old := c.ImageID(tag)
	outcome := obs.OK
	if err := c.Commit(e.Scope.Key, tag); err != nil {
		outcome = obs.Failed
		fmt.Fprintf(e.Stderr, "boxer: the next worktree runs image_setup again: %v\n", err)
	} else {
		_ = os.WriteFile(record, []byte(tag), 0o644)
		if old != "" {
			removeTag(e.VM.Name(), old) // --rebuild moved the tag off it
		}
	}
	e.event(obs.Pack, outcome, time.Since(start), map[string]any{"kind": "env", "image": image, "tag": tag})
}

// SweepEnvImages removes the committed environments unused for idle that no container was made from,
// and returns their tags. dry only names them.
func SweepEnvImages(idle time.Duration, dry bool) (tags []string) {
	if idle <= 0 {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(stateRoot(), "envimages", "*"))
	for _, p := range files {
		st, err := os.Stat(p)
		if err != nil || strings.HasSuffix(p, ".lock") || now().Sub(st.ModTime()) < idle {
			continue
		}
		bin, hash, _ := strings.Cut(filepath.Base(p), "-")
		tag := envImageRepo + ":" + hash
		if exec.Command(bin, "image", "inspect", tag).Run() == nil {
			if out, err := exec.Command(bin, "ps", "-aq", "--filter", "ancestor="+tag).Output(); err != nil || len(out) > 0 {
				continue
			}
			tags = append(tags, tag)
			if dry {
				continue
			}
			removeTag(bin, tag)
		}
		if !dry {
			_ = os.Remove(p)
			removeUnheldLock(p + ".lock")
		}
	}
	return tags
}
