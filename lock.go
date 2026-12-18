package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// AcquireLock takes the host-wide lock without waiting. `run` holds it for its
// whole life, and `clean` and a second `run` refuse while it is held: they
// would delete the job VMs of a live pool and exceed Apple's 2-VM limit.
func AcquireLock(path string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another tartrunner holds %s (a running pool owns the job VMs)", path)
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil // closing the descriptor drops the lock
}
