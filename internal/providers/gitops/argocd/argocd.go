// SPDX-License-Identifier: Apache-2.0

// Package argocd implements providers.GitOpsProvider for Argo CD: it reads Argo CD
// Applications from the cluster and emits engine-agnostic Changes (diffable via
// whatchanged.Differ) and failure events — the same contract as the flux package.
package argocd

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/whatchanged"
)

// application is the minimal Argo CD Application data the provider needs.
type application struct {
	Name, Namespace string
	DestNamespace   string      // spec.destination.namespace (where the workloads land)
	Sources         []appSource // every source, with its deployed and pending revisions
	DeployedAt      time.Time   // status.history[last].deployedAt
	HealthStatus    string      // status.health.status
	SyncStatus      string      // status.sync.status
	OperationPhase  string      // status.operationState.phase (Failed/Error => sync failed)
	Message         string      // status.operationState.message (failure context)
}

// ApplicationEvent is a single watch event for an Application.
type ApplicationEvent struct {
	Application application
}

// Reader is the cluster-read surface the provider depends on. The dynamic
// client-go implementation lives in dynamic.go; tests use a fake.
type Reader interface {
	ListApplications(ctx context.Context) ([]application, error)
	WatchApplications(ctx context.Context) (<-chan ApplicationEvent, error)
	// GetApplication fetches one Application as unstructured (deep inspection needs
	// status.conditions + status.resources, which the minimal `application` omits). A
	// NotFound error is returned verbatim so callers can distinguish "missing".
	GetApplication(ctx context.Context, namespace, name string) (*unstructured.Unstructured, error)
	// ListEvents returns recent Event lines for an involved object.
	ListEvents(ctx context.Context, namespace, name, kind string) ([]string, error)
}

// Provider implements providers.GitOpsProvider for Argo CD.
type Provider struct {
	reader Reader
	differ *whatchanged.Differ
}

// New builds an Argo CD provider from a Reader and a Differ.
func New(reader Reader, differ *whatchanged.Differ) *Provider {
	return &Provider{reader: reader, differ: differ}
}

// Changes lists Argo CD Applications and emits a Change per Git source: its repo +
// path, the deployed revision (ToRev), and the previously deployed revision
// (FromRev), both from status.history. A newer revision that is not synced, and a
// Helm source, are said in Change.Notes and never become a revision of a Change.
//
// An app with no deployed Git source is logged at Debug and skipped, so the blind
// spot is observable rather than silent.
//
// Namespace resolution (B2): an Application lives in the argocd namespace but
// deploys into spec.destination.namespace, so a query keyed on the workload
// namespace must match EITHER. When the filter still yields zero and a name is
// given, we retry name-matched across all namespaces so "no changes" is never a
// silent false negative — mirroring the flux provider.
//
// TimeWindow (G3): when w is non-zero, each Application emits a Change per source
// revision that landed IN the window (git-log on the resolved source repo,
// newest-first, capped at whatchanged.MaxWindowRevisions), so "what changed over the last N
// hours" surfaces the whole timeline — not just the current synced revision. A
// zero/unset window falls back to the single current-revision behavior. The
// enumeration is bounded so a wide window can't explode the output.
func (p *Provider) Changes(ctx context.Context, w providers.TimeWindow, sel providers.Selector) ([]providers.Change, error) {
	changes, _, err := p.ChangesLookup(ctx, w, sel)
	return changes, err
}

// ChangesLookup implements providers.ChangesLookupReporter: the same enumeration as
// Changes, plus what an empty result established. The distinction is free here — the
// skip that produces an empty list is right below, and it used to be dropped into a
// slog.Debug.
func (p *Provider) ChangesLookup(ctx context.Context, w providers.TimeWindow, sel providers.Selector) ([]providers.Change, providers.Lookup, error) {
	apps, err := p.reader.ListApplications(ctx)
	if err != nil {
		return nil, providers.Lookup{Reason: providers.LookupFailed}, err
	}
	scope := sel.Namespace
	if scope == "" {
		scope = providers.AllNamespaces
	}
	changes, lk := p.changesFor(ctx, w, apps, func(a application) bool {
		return matchesNamespace(a, sel.Namespace) && (sel.Name == "" || a.Name == sel.Name)
	})
	lk.Scopes = []string{scope}
	if len(changes) == 0 && sel.Name != "" {
		// B2 fallback: the named object may live in another namespace. The second pass
		// genuinely searches cluster-wide, so record that scope — and take its reason,
		// which is the more informed one for the object actually found by name.
		changes, lk = p.changesFor(ctx, w, apps, func(a application) bool { return a.Name == sel.Name })
		lk.Scopes = []string{scope, providers.AllNamespaces}
		if scope == providers.AllNamespaces {
			lk.Scopes = []string{providers.AllNamespaces}
		}
	}
	return changes, lk, nil
}

// changesFor maps the Applications accepted by keep into engine-agnostic Changes.
// With a non-zero window it expands each app into one Change per in-window source
// revision (G3); otherwise it emits the single current-revision Change.
func (p *Provider) changesFor(ctx context.Context, w providers.TimeWindow, apps []application, keep func(application) bool) ([]providers.Change, providers.Lookup) {
	var changes []providers.Change
	// LookupAbsent until an Application actually matches: the list WAS searched and
	// nothing carried that name/namespace. A match that is then skipped for having no
	// diffable source escalates to LookupUndiffable, because that object EXISTS and is
	// often the answer (an Application that has never synced has no revision).
	lk := providers.Lookup{Reason: providers.LookupAbsent}
	for _, a := range apps {
		if !keep(a) {
			continue
		}
		appChanges := p.appChanges(ctx, w, a)
		if len(appChanges) == 0 {
			slog.Debug("argocd: skipping application with no deployed Git source",
				"application", a.Namespace+"/"+a.Name)
			lk.Reason = providers.LookupUndiffable
			continue // not enough to locate a source diff
		}
		changes = append(changes, appChanges...)
	}
	return changes, lk
}

// appChanges maps one Application: a Change (or a window of them) per deployed Git
// source. What no Change of its own can say is noted on the first one.
func (p *Provider) appChanges(ctx context.Context, w providers.TimeWindow, a application) []providers.Change {
	var (
		out  []providers.Change
		rest []string
	)
	for _, s := range a.Sources {
		var notes []string
		if s.Pending != "" {
			notes = append(notes, fmt.Sprintf("revision %s of %s is pending, not deployed", s.Pending, s.name()))
		}
		switch {
		case !s.git():
			rest = append(rest, s.name()+" is not a Git source: not examined")
			rest = append(rest, notes...)
		case s.RepoURL == "" || s.Revision == "":
			rest = append(rest, notes...)
		default:
			changes := p.windowChanges(ctx, w, a, s)
			if len(changes) == 0 {
				changes = []providers.Change{mapApplication(a, s)}
			}
			changes[0].Notes = notes
			out = append(out, changes...)
		}
	}
	if len(out) > 0 {
		out[0].Notes = append(out[0].Notes, rest...)
	}
	return out
}

// windowChanges expands a source into one Change per revision up to the deployed one that landed
// within w (newest-first, capped by whatchanged.MaxWindowRevisions), each diffing the revision
// against its parent so the model sees the whole in-window timeline instead of only
// the current synced revision (G3). It returns nil — so the caller keeps today's
// single-revision behavior — when the window is zero, no Differ is wired, or the
// enumeration finds/resolves nothing.
func (p *Provider) windowChanges(ctx context.Context, w providers.TimeWindow, a application, s appSource) []providers.Change {
	if ctx.Err() != nil || p.differ == nil || (w.Start.IsZero() && w.End.IsZero()) {
		return nil
	}
	revs, err := p.differ.RevisionsInWindow(ctx, s.RepoURL, s.Revision, s.Path, w, whatchanged.MaxWindowRevisions)
	if err != nil || len(revs) == 0 {
		return nil // clone/log failure or nothing in window — fall back to current revision
	}
	out := make([]providers.Change, 0, len(revs))
	for _, r := range revs {
		c := mapApplication(a, s)
		c.FromRev = ""
		c.ToRev = r.SHA
		c.When = r.When
		out = append(out, c)
	}
	return out
}

// matchesNamespace reports whether an Application belongs to ns, accepting EITHER
// its own metadata.namespace OR its spec.destination.namespace (B2). Empty matches all.
func matchesNamespace(a application, ns string) bool {
	return ns == "" || a.Namespace == ns || a.DestNamespace == ns
}

// Diff resolves a Change's diff via the Differ. ctx is threaded into the Differ so
// a hung clone/patch is cancellable (per-investigation deadline).
func (p *Provider) Diff(ctx context.Context, c providers.Change) (providers.Diff, error) {
	return p.differ.ForChange(ctx, c)
}

// WatchFailures watches Argo CD Applications and emits a FailureEvent when an app
// is health-Degraded OR its last sync operation FAILED (operationState.phase ∈
// {Failed, Error}). The sync-operation check catches a failed reconcile that has
// not (yet) manifested as Degraded health — a signal the health-only check missed.
// The returned channel closes when the watch ends or ctx is done.
func (p *Provider) WatchFailures(ctx context.Context) (<-chan providers.FailureEvent, error) {
	src, err := p.reader.WatchApplications(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan providers.FailureEvent)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-src:
				if !ok {
					return
				}
				reason, failed := failureReason(ev.Application)
				if !failed {
					continue
				}
				a := ev.Application
				fe := providers.FailureEvent{
					Workload: providers.Workload{Kind: "Application", Name: a.Name, Namespace: a.Namespace},
					Engine:   providers.EngineArgoCD,
					Reason:   reason,
					Message:  a.Message,
				}
				select {
				case out <- fe:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

// failedOperation reports whether the last sync operation failed and still matters.
// The phase stays Failed until another operation runs, so an app that is Synced and
// Healthy today is not failing because of it.
func failedOperation(phase, sync, health string) bool {
	return (phase == "Failed" || phase == "Error") && (sync != "Synced" || health != "Healthy")
}

// failureReason classifies an Application as failing or not. It fires on
// health-Degraded and on a failed sync operation (see failedOperation); the returned reason names which condition fired (health takes
// precedence in the reason string). It deliberately does NOT fire on OutOfSync,
// which is the steady state of any app with auto-sync off or mid-drift, not a
// failure.
func failureReason(a application) (reason string, failed bool) {
	if a.HealthStatus == "Degraded" {
		return a.HealthStatus, true
	}
	if failedOperation(a.OperationPhase, a.SyncStatus, a.HealthStatus) {
		return "Sync" + a.OperationPhase, true
	}
	return "", false
}

// mapApplication builds an engine-agnostic Change from one source of an Application.
// When carries the deploy time of the revision so the change can be aligned against
// symptom timestamps (B1).
func mapApplication(a application, s appSource) providers.Change {
	return providers.Change{
		Workload: providers.Workload{Kind: "Application", Name: a.Name, Namespace: a.Namespace},
		Engine:   providers.EngineArgoCD,
		Type:     providers.ChangeSync,
		When:     s.DeployedAt,
		Source:   providers.SourceRef{RepoURL: s.RepoURL, Path: s.Path},
		FromRev:  s.PrevRevision,
		ToRev:    s.Revision,
	}
}

// parseRevision extracts the commit SHA from a revision string. Argo CD revisions
// are usually bare SHAs; tolerate "<ref>@sha1:<sha>" and "<ref>/<sha>" too.
func parseRevision(rev string) string {
	if i := strings.LastIndex(rev, ":"); i >= 0 {
		return rev[i+1:]
	}
	if i := strings.LastIndex(rev, "/"); i >= 0 {
		return rev[i+1:]
	}
	return rev
}

// ListFailures returns a one-shot snapshot of unhealthy Argo CD Applications
// (Health=Degraded, Sync=OutOfSync, or OperationPhase Failed/Error) without
// starting watch informers. A missing Application CRD (404) returns nil, nil.
func (p *Provider) ListFailures(ctx context.Context, namespace string) ([]providers.FailureEvent, error) {
	apps, err := p.reader.ListApplications(ctx)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []providers.FailureEvent
	for _, a := range apps {
		if !matchesNamespace(a, namespace) {
			continue
		}
		reason, failed := failureReason(a)
		if !failed && a.SyncStatus == "OutOfSync" {
			reason, failed = "OutOfSync", true
		}
		if !failed {
			continue
		}
		out = append(out, providers.FailureEvent{
			Workload: providers.Workload{Kind: "Application", Name: a.Name, Namespace: a.Namespace},
			Engine:   providers.EngineArgoCD,
			Reason:   reason,
			Message:  a.Message,
			When:     a.DeployedAt,
		})
	}
	return out, nil
}

var (
	_ providers.GitOpsProvider      = (*Provider)(nil)
	_ providers.GitOpsInspector     = (*Provider)(nil)
	_ providers.GitOpsFailureLister = (*Provider)(nil)
)
