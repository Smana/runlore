// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"
)

// Ctrl-C must cancel the scenario, not kill the process before its teardown.
func TestCtrlCCancelsALiveCampaign(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, stop := untilInterrupted(parent)
	defer stop()
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the signal did not cancel the campaign")
	}
	if parent.Err() != nil {
		t.Fatal("an interruption must stay distinguishable from a tripped token budget")
	}
}
