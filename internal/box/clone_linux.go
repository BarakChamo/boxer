package box

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"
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

// born is when the file at path was made, or "" where the filesystem does not say. The syscall package
// has no statx.
func born(path string, _ *syscall.Stat_t) string {
	sysStatx := map[string]uintptr{"amd64": 332, "arm64": 291}[runtime.GOARCH]
	const atFdcwd, wantBtime, btimeAt = -100, 0x800, 80
	name, err := syscall.BytePtrFromString(path)
	if err != nil || sysStatx == 0 {
		return ""
	}
	var buf [256]byte
	fd := atFdcwd
	if _, _, errno := syscall.Syscall6(sysStatx, uintptr(fd), uintptr(unsafe.Pointer(name)), 0, wantBtime, uintptr(unsafe.Pointer(&buf)), 0); errno != 0 ||
		binary.NativeEndian.Uint32(buf[:])&wantBtime == 0 {
		return ""
	}
	return fmt.Sprintf("%d.%d", binary.NativeEndian.Uint64(buf[btimeAt:]), binary.NativeEndian.Uint32(buf[btimeAt+8:]))
}

// changedAt is when the file st describes last changed in any way, which no program can set.
func changedAt(st *syscall.Stat_t) int64 { return st.Ctim.Nano() }
