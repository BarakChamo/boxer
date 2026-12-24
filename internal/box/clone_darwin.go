package box

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// cloneAt clones the file or whole directory base of a into b, sharing its blocks (APFS).
func cloneAt(a, b *os.File, base string) error {
	const sysClonefileat, noFollow = 462, 1
	name, err := syscall.BytePtrFromString(base)
	if err != nil {
		return err
	}
	if _, _, errno := syscall.Syscall6(sysClonefileat, a.Fd(), uintptr(unsafe.Pointer(name)), b.Fd(), uintptr(unsafe.Pointer(name)), noFollow, 0); errno != 0 {
		return &os.PathError{Op: "clone", Path: base, Err: errno}
	}
	return nil
}

// born is when the file st describes was made.
func born(_ string, st *syscall.Stat_t) string {
	return fmt.Sprintf("%d.%d", st.Birthtimespec.Sec, st.Birthtimespec.Nsec)
}

// changedAt is when the file st describes last changed in any way, which no program can set.
func changedAt(st *syscall.Stat_t) int64 { return st.Ctimespec.Nano() }
