// SPDX-License-Identifier: Apache-2.0

package action

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestClusterGuardRefusesOtherClusters(t *testing.T) {
	inner := &gatedExec{}
	guard := NewClusterGuard(inner, "prod-us")

	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{"remote cluster", "prod-eu"},
		{"empty cluster", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			act := suspendApp()
			act.Cluster = tc.cluster
			err := guard.Execute(context.Background(), act)
			if err == nil {
				t.Fatalf("Execute(%q) succeeded, want error", tc.cluster)
			}
			if !strings.Contains(err.Error(), "actions are not enabled for cluster") {
				t.Errorf("err = %q, want actions-not-enabled message", err)
			}
			if len(inner.ran) != 0 {
				t.Fatalf("inner executed %d times, want 0", len(inner.ran))
			}
		})
	}
}

func TestClusterGuardAllowsActionsClusterAndRevertPR(t *testing.T) {
	inner := &gatedExec{}
	guard := NewClusterGuard(inner, "prod-us")

	clusterAct := suspendApp()
	clusterAct.Cluster = "prod-us"
	if err := guard.Execute(context.Background(), clusterAct); err != nil {
		t.Fatalf("Execute on actionsCluster failed: %v", err)
	}

	revertAct := validRevertAction("org/gitops")
	revertAct.Cluster = "prod-eu"
	if err := guard.Execute(context.Background(), revertAct); err != nil {
		t.Fatalf("Execute revert_pr on remote cluster failed: %v", err)
	}

	if len(inner.ran) != 2 {
		t.Fatalf("inner ran %d times, want 2", len(inner.ran))
	}
	if inner.ran[0].Op != "suspend" || inner.ran[0].Cluster != "prod-us" {
		t.Errorf("ran[0] = %+v, want suspend on prod-us", inner.ran[0])
	}
	if inner.ran[1].Op != "revert_pr" || inner.ran[1].Cluster != "prod-eu" {
		t.Errorf("ran[1] = %+v, want revert_pr on prod-eu", inner.ran[1])
	}
}

func TestClusterGuardWithoutActionsClusterRefusesEmptyCluster(t *testing.T) {
	inner := &gatedExec{}
	guard := NewClusterGuard(inner, "")

	act := suspendApp()
	act.Cluster = ""
	if err := guard.Execute(context.Background(), act); err == nil {
		t.Fatal("Execute with empty actionsCluster and empty action Cluster succeeded, want refusal")
	}
	if len(inner.ran) != 0 {
		t.Fatalf("inner ran %d times, want 0", len(inner.ran))
	}

	// revert_pr is Git-only and remains allowed even when actionsCluster is empty.
	revertAct := validRevertAction("org/gitops")
	revertAct.Cluster = "prod-eu"
	if err := guard.Execute(context.Background(), revertAct); err != nil {
		t.Fatalf("Execute revert_pr with empty actionsCluster failed: %v", err)
	}
	if len(inner.ran) != 1 {
		t.Fatalf("inner ran %d times, want 1", len(inner.ran))
	}
}

func TestClusterGuardPreflightDelegation(t *testing.T) {
	t.Run("delegates when inner implements Preflighter", func(t *testing.T) {
		innerErr := errors.New("inner preflight refusal")
		inner := &gatedExec{refuse: innerErr}
		guard := NewClusterGuard(inner, "prod-us")

		p, ok := guard.(Preflighter)
		if !ok {
			t.Fatal("NewClusterGuard result does not implement Preflighter")
		}

		// Disallowed cluster is refused BEFORE calling inner.Preflight.
		remote := suspendApp()
		remote.Cluster = "prod-eu"
		if err := p.Preflight(context.Background(), remote); err == nil || errors.Is(err, innerErr) {
			t.Fatalf("Preflight(remote) = %v, want cluster refusal without calling inner", err)
		}
		if inner.checked != 0 {
			t.Fatalf("inner.Preflight called %d times on disallowed cluster, want 0", inner.checked)
		}

		// Allowed cluster delegates to inner.Preflight.
		allowed := suspendApp()
		allowed.Cluster = "prod-us"
		if err := p.Preflight(context.Background(), allowed); !errors.Is(err, innerErr) {
			t.Fatalf("Preflight(allowed) = %v, want %v", err, innerErr)
		}
		if inner.checked != 1 {
			t.Fatalf("inner.Preflight called %d times, want 1", inner.checked)
		}

		// revert_pr on a remote cluster delegates to inner.Preflight.
		inner.refuse = nil
		revert := validRevertAction("org/gitops")
		revert.Cluster = "prod-eu"
		if err := p.Preflight(context.Background(), revert); err != nil {
			t.Fatalf("Preflight(remote revert_pr) = %v, want nil", err)
		}
		if inner.checked != 2 {
			t.Fatalf("inner.Preflight called %d times, want 2", inner.checked)
		}
	})

	t.Run("returns nil for allowed actions when inner is not a Preflighter", func(t *testing.T) {
		guard := NewClusterGuard(&fakeExec{}, "prod-us")
		p := guard.(Preflighter)

		remote := suspendApp()
		remote.Cluster = "prod-eu"
		if err := p.Preflight(context.Background(), remote); err == nil {
			t.Fatal("Preflight(remote) = nil, want cluster refusal")
		}

		allowed := suspendApp()
		allowed.Cluster = "prod-us"
		if err := p.Preflight(context.Background(), allowed); err != nil {
			t.Fatalf("Preflight(allowed) = %v, want nil", err)
		}
	})
}
