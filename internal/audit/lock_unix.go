// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package audit

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// lockWait bounds how long a writer waits for another process, so that a stuck one
// becomes a refused action and not a hang.
const lockWait = 5 * time.Second

// lockFile takes an advisory lock on f and returns the function that releases it.
// Two processes share the file for a short time during a failover, and `lore curate`
// writes to it beside a running server.
func lockFile(f *os.File, exclusive bool) (func(), error) {
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	fd := int(f.Fd()) //nolint:gosec // G115: a file descriptor fits an int
	deadline := time.Now().Add(lockWait)
	for {
		err := syscall.Flock(fd, how|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = syscall.Flock(fd, syscall.LOCK_UN) }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			return nil, fmt.Errorf("audit: lock %s: %w", f.Name(), err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
