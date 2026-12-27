// SPDX-License-Identifier: Apache-2.0

//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package audit

import "os"

// lockFile is a no-op where flock does not exist: the server runs on Linux.
func lockFile(*os.File, bool) (func(), error) { return func() {}, nil }
