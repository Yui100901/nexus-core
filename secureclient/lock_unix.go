//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package secureclient

import (
	"os"
	"syscall"
)

// The OS drops this lock on exit, including a crash.
func lock(dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
