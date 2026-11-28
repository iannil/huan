//go:build linux || darwin

package snapshot

import (
	"errors"
	"os"
	"syscall"
)

func lockFile(path string) (func(), bool, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	// Never unlink the lock file: replacing its inode would allow two holders.
	return func() { _ = f.Close() }, true, nil
}
