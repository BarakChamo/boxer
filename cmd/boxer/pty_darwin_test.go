package main

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// openPTY opens a pseudo-terminal and returns its terminal end, the side a shell would read.
func openPTY() (master, tty *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	var name [128]byte
	for _, req := range []uintptr{syscall.TIOCPTYGRANT, syscall.TIOCPTYUNLK} {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), req, 0); e != 0 {
			_ = master.Close()
			return nil, nil, e
		}
	}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))); e != 0 {
		_ = master.Close()
		return nil, nil, e
	}
	tty, err = os.OpenFile(strings.TrimRight(string(name[:]), "\x00"), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
	}
	return master, tty, err
}
