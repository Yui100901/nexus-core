package secureclient

import (
	"path/filepath"
	"syscall"
)

func lock(dir string) (func(), error) {
	path, err := syscall.UTF16PtrFromString(filepath.Join(dir, ".access.lock"))
	if err != nil {
		return nil, err
	}
	// An exclusive handle is released even if the process exits unexpectedly.
	h, err := syscall.CreateFile(path, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return func() { syscall.CloseHandle(h) }, nil
}
