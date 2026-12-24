package box

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
)

// cloneAt clones the file or whole directory base of a into b, sharing its blocks (btrfs, XFS). It fails
// on a filesystem that cannot, such as ext4.
func cloneAt(a, b *os.File, base string) error {
	cmd := exec.Command("cp", "-a", "--reflink=always", "-T", "--", "/proc/self/fd/3/"+base, "/proc/self/fd/4/"+base)
	cmd.ExtraFiles = []*os.File{a, b}
	if out, err := cmd.CombinedOutput(); err != nil {
		first, _, _ := bytes.Cut(out, []byte("\n"))
		return fmt.Errorf("clone %s: %w: %s", base, err, first)
	}
	return nil
}
