// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"context"
	"errors"
	"fmt"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/kubernetes"
)

// Permission describes a single Kubernetes RBAC resource action required by RunLore.
type Permission struct {
	Verb        string
	Group       string
	Resource    string
	Subresource string
	Namespace   string
}

// String formats the permission in a human-readable form such as "list pods",
// "get pods/log in flux-system", or "watch kustomizations.kustomize.toolkit.fluxcd.io".
func (p Permission) String() string {
	target := p.Resource
	if p.Group != "" {
		target += "." + p.Group
	}
	if p.Subresource != "" {
		target += "/" + p.Subresource
	}
	if p.Namespace != "" {
		return fmt.Sprintf("%s %s in %s", p.Verb, target, p.Namespace)
	}
	return fmt.Sprintf("%s %s", p.Verb, target)
}

// ProbeResult reports the reachability, server version, and missing RBAC
// permissions observed for a single cluster.
type ProbeResult struct {
	Cluster   string
	Reachable bool
	Version   string
	Missing   []Permission
	Err       error
}

// RequiredPermissions returns the baseline Kubernetes RBAC permissions RunLore
// needs to investigate incidents on a cluster for the given GitOps engine and
// controller log namespaces. It intentionally never requests secrets or configmaps.
func RequiredPermissions(engine string, podLogNamespaces []string) []Permission {
	perms := []Permission{
		{Verb: "list", Resource: "pods"},
		{Verb: "list", Resource: "events"},
		{Verb: "list", Resource: "nodes"},
		{Verb: "get", Group: "apps", Resource: "replicasets"},
		{Verb: "get", Group: "apps", Resource: "deployments"},
		{Verb: "get", Group: "apps", Resource: "statefulsets"},
		{Verb: "get", Group: "apps", Resource: "daemonsets"},
		{Verb: "get", Group: "batch", Resource: "jobs"},
		{Verb: "get", Group: "batch", Resource: "cronjobs"},
	}

	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "", "flux":
		perms = append(perms,
			Permission{Verb: "watch", Group: "kustomize.toolkit.fluxcd.io", Resource: "kustomizations"},
			Permission{Verb: "watch", Group: "helm.toolkit.fluxcd.io", Resource: "helmreleases"},
			Permission{Verb: "list", Group: "source.toolkit.fluxcd.io", Resource: "gitrepositories"},
		)
	case "argocd":
		perms = append(perms,
			Permission{Verb: "watch", Group: "argoproj.io", Resource: "applications"},
		)
	}

	for _, raw := range podLogNamespaces {
		ns := strings.TrimSpace(raw)
		if ns == "" {
			continue
		}
		perms = append(perms, Permission{
			Verb:        "get",
			Resource:    "pods",
			Subresource: "log",
			Namespace:   ns,
		})
	}

	return perms
}

type contextVersionDiscovery interface {
	ServerVersionWithContext(ctx context.Context) (*version.Info, error)
}

// Probe checks cluster reachability via the server version endpoint and then
// verifies each required permission using SelfSubjectAccessReview. A transport
// or authorization error stops the probe and marks the cluster unreachable; an
// allowed=false review records the permission in Missing while keeping the
// cluster reachable.
func Probe(ctx context.Context, cs kubernetes.Interface, cluster string, need []Permission) ProbeResult {
	res := ProbeResult{Cluster: cluster}
	if cs == nil {
		res.Err = errors.New("kubernetes client is nil")
		return res
	}

	disc := cs.Discovery()
	var (
		info *version.Info
		err  error
	)
	if cv, ok := disc.(contextVersionDiscovery); ok {
		info, err = cv.ServerVersionWithContext(ctx)
	} else {
		info, err = disc.ServerVersion()
	}
	if err != nil {
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
			res.Err = fmt.Errorf("version check auth denied: %w", err)
		} else {
			res.Err = fmt.Errorf("version check: %w", err)
		}
		return res
	}
	if info != nil {
		res.Version = info.GitVersion
	}

	ssarClient := cs.AuthorizationV1().SelfSubjectAccessReviews()
	for _, p := range need {
		sar := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace:   p.Namespace,
					Verb:        p.Verb,
					Group:       p.Group,
					Resource:    p.Resource,
					Subresource: p.Subresource,
				},
			},
		}
		resp, err := ssarClient.Create(ctx, sar, metav1.CreateOptions{})
		if err != nil {
			if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
				res.Err = fmt.Errorf("permission check %s auth denied: %w", p, err)
			} else {
				res.Err = fmt.Errorf("permission check %s: %w", p, err)
			}
			return res
		}
		if !resp.Status.Allowed {
			res.Missing = append(res.Missing, p)
		}
	}

	res.Reachable = true
	return res
}
