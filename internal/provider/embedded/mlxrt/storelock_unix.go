//go:build !windows

package mlxrt

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const storeLockFile = ".llmtui-store.lock"

// ErrStoreBusy is returned when an exclusive store operation (prune) cannot
// proceed because an MLX worker or import holds a shared lock, or vice versa.
var ErrStoreBusy = errors.New("MLX store is currently in use by an active worker or import")

type storeLock struct {
	file *os.File
}

// acquireStoreLock acquires a non-blocking POSIX flock on <store>/.llmtui-store.lock.
// Workers and imports acquire a shared lock (multiple concurrent readers OK);
// destructive pruning acquires an exclusive lock so it can never race an active
// worker or import.
func acquireStoreLock(storeDir string, exclusive bool) (*storeLock, error) {
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare MLX store lock dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(storeDir, storeLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open MLX store lock: %w", err)
	}
	how := unix.LOCK_SH | unix.LOCK_NB
	if exclusive {
		how = unix.LOCK_EX | unix.LOCK_NB
	}
	if err := unix.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrStoreBusy
		}
		return nil, fmt.Errorf("lock MLX store: %w", err)
	}
	return &storeLock{file: f}, nil
}

func (l *storeLock) release() {
	if l == nil || l.file == nil {
		return
	}
	_ = unix.Flock(int(l.file.Fd()), unix.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}
