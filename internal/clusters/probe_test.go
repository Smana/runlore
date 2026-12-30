// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

func TestPermissionString(t *testing.T) {
	tests := []struct {
		name string
		perm Permission
		want string
	}{
		{
			name: "core resource",
			perm: Permission{Verb: "list", Resource: "pods"},
			want: "list pods",
		},
		{
			name: "subresource with namespace",
			perm: Permission{Verb: "get", Resource: "pods", Subresource: "log", Namespace: "flux-system"},
			want: "get pods/log in flux-system",
		},
		{
			name: "grouped resource",
			perm: Permission{Verb: "watch", Group: "kustomize.toolkit.fluxcd.io", Resource: "kustomizations"},
			want: "watch kustomizations.kustomize.toolkit.fluxcd.io",
		},
		{
			name: "grouped resource with subresource and namespace",
			perm: Permission{Verb: "get", Group: "apps", Resource: "deployments", Subresource: "status", Namespace: "payments"},
			want: "get deployments.apps/status in payments",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.perm.String(); got != tc.want {
				t.Fatalf("Permission.String() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRequiredPermissionsFlux(t *testing.T) {
	for _, engine := range []string{"", "flux"} {
		t.Run("engine="+engine, func(t *testing.T) {
			perms := RequiredPermissions(engine, []string{"flux-system", ""})

			got := make(map[string]bool, len(perms))
			for _, p := range perms {
				if p.Resource == "secrets" || p.Resource == "configmaps" {
					t.Fatalf("unexpected sensitive permission: %s", p)
				}
				if p.Group == "argoproj.io" {
					t.Fatalf("unexpected argocd permission in flux set: %s", p)
				}
				got[p.String()] = true
			}

			want := []string{
				"list pods",
				"list events",
				"list nodes",
				"watch kustomizations.kustomize.toolkit.fluxcd.io",
				"watch helmreleases.helm.toolkit.fluxcd.io",
				"list gitrepositories.source.toolkit.fluxcd.io",
				"get pods/log in flux-system",
			}
			for _, w := range want {
				if !got[w] {
					t.Errorf("missing expected permission %q in %v", w, perms)
				}
			}
		})
	}
}

func TestRequiredPermissionsArgo(t *testing.T) {
	perms := RequiredPermissions("argocd", []string{"argocd"})

	got := make(map[string]bool, len(perms))
	for _, p := range perms {
		if p.Resource == "secrets" || p.Resource == "configmaps" {
			t.Fatalf("unexpected sensitive permission: %s", p)
		}
		if strings.Contains(p.Group, "fluxcd.io") {
			t.Fatalf("unexpected flux permission in argocd set: %s", p)
		}
		got[p.String()] = true
	}

	want := []string{
		"list pods",
		"list events",
		"list nodes",
		"watch applications.argoproj.io",
		"get pods/log in argocd",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing expected permission %q in %v", w, perms)
		}
	}
}

func TestProbeReportsMissingPermissions(t *testing.T) {
	cs := fake.NewClientset()
	fd, ok := cs.Discovery().(*fakediscovery.FakeDiscovery)
	if !ok {
		t.Fatalf("expected *fakediscovery.FakeDiscovery, got %T", cs.Discovery())
	}
	fd.FakedServerVersion = &version.Info{GitVersion: "v1.35.0"}

	cs.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateAction)
		if !ok {
			return false, nil, nil
		}
		sar, ok := createAction.GetObject().(*authorizationv1.SelfSubjectAccessReview)
		if !ok {
			return false, nil, nil
		}
		out := sar.DeepCopy()
		attr := out.Spec.ResourceAttributes
		out.Status.Allowed = attr == nil || attr.Resource != "pods" || attr.Subresource != "log"
		return true, out, nil
	})

	need := RequiredPermissions("flux", []string{"flux-system"})
	res := Probe(context.Background(), cs, "prod-eu", need)

	if res.Cluster != "prod-eu" {
		t.Errorf("Cluster = %q, want %q", res.Cluster, "prod-eu")
	}
	if !res.Reachable {
		t.Errorf("Reachable = false, want true (err=%v)", res.Err)
	}
	if res.Version != "v1.35.0" {
		t.Errorf("Version = %q, want %q", res.Version, "v1.35.0")
	}
	if res.Err != nil {
		t.Errorf("Err = %v, want nil", res.Err)
	}
	if len(res.Missing) != 1 {
		t.Fatalf("len(Missing) = %d, want 1 (%v)", len(res.Missing), res.Missing)
	}
	if got, want := res.Missing[0].String(), "get pods/log in flux-system"; got != want {
		t.Errorf("Missing[0] = %q, want %q", got, want)
	}
}

func TestProbeUnreachable(t *testing.T) {
	tests := []struct {
		name      string
		discErr   error
		checkAuth bool
	}{
		{
			name:    "transport error",
			discErr: errors.New("dial tcp 10.0.0.1:6443: i/o timeout"),
		},
		{
			name:      "unauthorized",
			discErr:   apierrors.NewUnauthorized("invalid bearer token"),
			checkAuth: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			fd, ok := cs.Discovery().(*fakediscovery.FakeDiscovery)
			if !ok {
				t.Fatalf("expected *fakediscovery.FakeDiscovery, got %T", cs.Discovery())
			}
			fd.PrependReactor("*", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.discErr
			})

			res := Probe(context.Background(), cs, "staging", RequiredPermissions("flux", nil))
			if res.Cluster != "staging" {
				t.Errorf("Cluster = %q, want %q", res.Cluster, "staging")
			}
			if res.Reachable {
				t.Errorf("Reachable = true, want false")
			}
			if res.Err == nil {
				t.Fatalf("Err = nil, want non-nil")
			}
			if !errors.Is(res.Err, tc.discErr) {
				t.Errorf("Err = %v, want wrapped %v", res.Err, tc.discErr)
			}
			if tc.checkAuth && !apierrors.IsUnauthorized(res.Err) {
				t.Errorf("expected unauthorized error, got %v", res.Err)
			}
		})
	}
}

func TestProbeSSARErrorStopsAndReportsUnreachable(t *testing.T) {
	tests := []struct {
		name    string
		ssarErr error
	}{
		{
			name:    "forbidden",
			ssarErr: apierrors.NewForbidden(schema.GroupResource{Group: "authorization.k8s.io", Resource: "selfsubjectaccessreviews"}, "", errors.New("cannot create SSAR")),
		},
		{
			name:    "transport error",
			ssarErr: errors.New("connection reset by peer"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			fd, ok := cs.Discovery().(*fakediscovery.FakeDiscovery)
			if !ok {
				t.Fatalf("expected *fakediscovery.FakeDiscovery, got %T", cs.Discovery())
			}
			fd.FakedServerVersion = &version.Info{GitVersion: "v1.35.0"}

			calls := 0
			cs.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				calls++
				if calls == 2 {
					return true, nil, tc.ssarErr
				}
				createAction := action.(k8stesting.CreateAction)
				out := createAction.GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
				out.Status.Allowed = true
				return true, out, nil
			})

			need := RequiredPermissions("flux", []string{"flux-system"})
			res := Probe(context.Background(), cs, "prod-us", need)

			if res.Reachable {
				t.Errorf("Reachable = true, want false")
			}
			if res.Err == nil {
				t.Fatalf("Err = nil, want non-nil")
			}
			if !errors.Is(res.Err, tc.ssarErr) {
				t.Errorf("Err = %v, want wrapped %v", res.Err, tc.ssarErr)
			}
			if calls != 2 {
				t.Errorf("SSAR calls = %d, want 2 (should stop at first error)", calls)
			}
		})
	}
}

func TestProbeRespectsContextCancellation(t *testing.T) {
	t.Parallel()

	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	t.Cleanup(func() {
		close(unblock)
		srv.Close()
	})

	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	res := Probe(ctx, cs, "slow-cluster", RequiredPermissions("flux", nil))
	elapsed := time.Since(start)

	if res.Reachable {
		t.Errorf("Reachable = true, want false")
	}
	if !errors.Is(res.Err, context.DeadlineExceeded) {
		t.Errorf("Err = %v, want context.DeadlineExceeded", res.Err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("Probe took %v, expected prompt cancellation after 50ms timeout", elapsed)
	}
}
