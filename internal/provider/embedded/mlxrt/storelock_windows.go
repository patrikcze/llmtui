//go:build windows

package mlxrt

import "errors"

// ErrStoreBusy is returned when an exclusive store operation cannot proceed.
var ErrStoreBusy = errors.New("MLX store is currently in use by an active worker or import")

type storeLock struct{}

func acquireStoreLock(_ string, exclusive bool) (*storeLock, error) {
	if exclusive {
		return nil, errors.New("MLX store locking for destructive prune is only supported on Unix/macOS")
	}
	return &storeLock{}, nil
}

func (l *storeLock) release() {}
