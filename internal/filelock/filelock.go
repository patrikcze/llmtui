// Package filelock serializes a read-modify-write of a shared file between
// processes. The lock is a separate, permanent "<path>.lock" file: the data
// file itself is replaced by rename (internal/atomicfile), and a lock on a
// renamed file would protect nothing.
//
// The lock is advisory. It is an flock(2) lock on Unix, which the Swift apps
// can take on the same file, and a LockFileEx lock on Windows. The operating
// system releases it when the holder exits, so a crash cannot leave it held.
// The lock file is never deleted, because removing it would let two processes
// lock different files under the same name.
//
// A leaf package: it imports nothing from this module.
package filelock

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// ErrTimeout reports that another process held the lock for too long.
var ErrTimeout = errors.New("timed out waiting for another process")

// DefaultTimeout suits the short transactions this package is meant for.
const DefaultTimeout = 5 * time.Second

const retryInterval = 5 * time.Millisecond

// Suffix is appended to the protected path to name its lock file.
const Suffix = ".lock"

// Acquire takes the exclusive lock for path and returns the function that
// releases it. The directory must exist.
func Acquire(path string, timeout time.Duration) (release func(), err error) {
	file, err := os.OpenFile(path+Suffix, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	deadline := time.Now().Add(timeout)
	for {
		locked, err := tryLock(file)
		if err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", file.Name(), err)
		}
		if locked {
			return func() {
				_ = unlock(file)
				_ = file.Close()
			}, nil
		}
		if !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", path+Suffix, ErrTimeout)
		}
		time.Sleep(retryInterval)
	}
}
