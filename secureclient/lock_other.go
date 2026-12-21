//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package secureclient

import (
	"os"
	"path/filepath"
)

func lock(dir string) (func(), error) {
	path := filepath.Join(dir, ".access.lock")
	if err := os.Mkdir(path, 0700); err != nil {
		return nil, err
	}
	return func() { os.Remove(path) }, nil
}
