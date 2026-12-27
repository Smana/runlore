// SPDX-License-Identifier: Apache-2.0

package providers

import (
	"errors"
	"time"
)

type transientError struct {
	err   error
	after time.Duration
}

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

// Transient marks err as a failure that may pass. after is the wait the server asked for,
// zero when it asked for none. A nil err stays nil.
func Transient(err error, after time.Duration) error {
	if err == nil {
		return nil
	}
	return &transientError{err: err, after: after}
}

// IsTransient reports whether err carries that mark, and the wait.
func IsTransient(err error) (after time.Duration, ok bool) {
	var t *transientError
	if !errors.As(err, &t) {
		return 0, false
	}
	return t.after, true
}
