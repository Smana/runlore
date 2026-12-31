// SPDX-License-Identifier: Apache-2.0

package flux

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"

	"github.com/Smana/runlore/internal/providers"
)

// fluxSystemNamespace is where Flux objects conventionally live, regardless of the
// namespace a workload they manage runs in.
const fluxSystemNamespace = "flux-system"

// lastAppliedAnnotation is stripped from cached watch objects to keep informer
// memory bounded across many clusters.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// Flux CRD resources (v1).
var (
	kustomizationGVR = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	helmReleaseGVR   = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	gitRepositoryGVR = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}
	eventsGVR        = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "events"}
)

// kindToGVR maps the Flux Kinds the inspector understands to their GVR.
var kindToGVR = map[string]schema.GroupVersionResource{
	"Kustomization":    kustomizationGVR,
	"GitRepository":    gitRepositoryGVR,
	"HelmRelease":      helmReleaseGVR,
	"OCIRepository":    {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"},
	"HelmRepository":   {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "helmrepositories"},
	"HelmChart":        {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "helmcharts"},
	"Bucket":           {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "buckets"},
	"ExternalArtifact": {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "externalartifacts"},
}

// GitOpsKinds returns, sorted, every Flux Kind this provider can actually resolve.
//
// It exists so nothing has to restate the list. The investigation tools used to keep
// their own copy, and it diverged on its first edit: ExternalArtifact is in kindToGVR
// and RBAC-granted in the chart, yet gitops_resource_status answered "ExternalArtifact
// is not a GitOps object these tools can resolve" and pointed the model at pod_status —
// false in every clause, on a kind this repo's own eval renders as a source node.
// Deriving the list makes that divergence unrepresentable rather than merely tested for.
func GitOpsKinds() []string { return slices.Sorted(maps.Keys(kindToGVR)) }

// GitOpsResources returns, sorted, the API resource (plural) name of every Kind
// GitOpsKinds advertises — what an RBAC rule has to grant for those reads to succeed.
func GitOpsResources() []string {
	out := make([]string, 0, len(kindToGVR))
	for _, gvr := range kindToGVR {
		out = append(out, gvr.Resource)
	}
	slices.Sort(out)
	return out
}

// WatchState reports whether a cluster's GitOps watch is healthy.
type WatchState func(up bool)

type watchSlotState uint8

const (
	slotUnknown watchSlotState = iota
	slotUp
	slotDown
	slotNotFound
)

type watchSlot struct {
	state watchSlotState
	gen   uint64
}

// dynamicReader reads Flux CRDs as unstructured objects via the dynamic client.
type dynamicReader struct {
	client       dynamic.Interface
	onState      WatchState
	resyncPeriod time.Duration

	watchMu    sync.Mutex
	watchGen   uint64
	watchSlots map[string]watchSlot
}

// NewDynamicReader builds a Reader backed by a client-go dynamic client.
func NewDynamicReader(client dynamic.Interface) Reader {
	return NewDynamicReaderWithWatchState(client, nil)
}

// NewDynamicReaderWithWatchState builds a Reader backed by a client-go dynamic
// client and reports watch health changes to onState. When multiple resource
// watches run on the same reader (Kustomizations and HelmReleases), onState
// receives true when at least one watch is up and every other watch is either
// up or missing its optional CRD (404 / no-match).
func NewDynamicReaderWithWatchState(client dynamic.Interface, onState WatchState) Reader {
	return &dynamicReader{
		client:       client,
		onState:      onState,
		resyncPeriod: 10 * time.Minute,
	}
}

func (r *dynamicReader) prepareWatchSlots(slots ...string) {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	r.watchSlots = make(map[string]watchSlot, len(slots))
	for _, slot := range slots {
		r.watchGen++
		r.watchSlots[slot] = watchSlot{state: slotUnknown, gen: r.watchGen}
	}
	if r.onState != nil {
		r.onState(slotsHealthy(r.watchSlots))
	}
}

func (r *dynamicReader) registerWatchSlot(slot string) uint64 {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	if r.watchSlots == nil {
		r.watchSlots = make(map[string]watchSlot)
	}
	r.watchGen++
	gen := r.watchGen
	r.watchSlots[slot] = watchSlot{state: slotUnknown, gen: gen}
	if r.onState != nil {
		r.onState(slotsHealthy(r.watchSlots))
	}
	return gen
}

func (r *dynamicReader) reportWatch(slot string, gen uint64, state watchSlotState) {
	if r.onState == nil {
		return
	}
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	cur, ok := r.watchSlots[slot]
	if !ok || cur.gen != gen {
		return
	}
	cur.state = state
	r.watchSlots[slot] = cur
	r.onState(slotsHealthy(r.watchSlots))
}

// slotsHealthy reports whether the aggregate Flux watch state is healthy: at
// least one slot must be up, and every other slot must be up or notFound
// (optional CRD absent). Any unknown or down slot, or all slots notFound,
// reports false.
func slotsHealthy(slots map[string]watchSlot) bool {
	if len(slots) == 0 {
		return false
	}
	hasUp := false
	for _, sl := range slots {
		switch sl.state {
		case slotUp:
			hasUp = true
		case slotNotFound:
			// Optional CRD not installed; healthy if another Flux CRD watch is up.
		default:
			return false
		}
	}
	return hasUp
}

func isCRDNotFound(err error) bool {
	return apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
}

func isInitialEventsEndBookmark(obj runtime.Object) bool {
	acc, err := meta.Accessor(obj)
	if err != nil {
		return false
	}
	return acc.GetAnnotations()[metav1.InitialEventsAnnotationKey] == "true"
}

type observingWatch struct {
	ch   chan watch.Event
	stop func()
}

func (w *observingWatch) Stop() {
	w.stop()
}

func (w *observingWatch) ResultChan() <-chan watch.Event {
	return w.ch
}

func newObservingWatch(
	ctx context.Context,
	inner watch.Interface,
	waitForInitialEnd bool,
	onUp func(),
	onErr func(error),
) watch.Interface {
	ch := make(chan watch.Event)
	stopCh := make(chan struct{})
	var stopped atomic.Bool
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			stopped.Store(true)
			close(stopCh)
			inner.Stop()
		})
	}
	go func() {
		defer close(ch)
		defer stop()
		src := inner.ResultChan()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case ev, ok := <-src:
				if !ok || stopped.Load() || ctx.Err() != nil {
					return
				}
				switch ev.Type {
				case watch.Error:
					if onErr != nil {
						onErr(apierrors.FromObject(ev.Object))
					}
				case watch.Bookmark:
					if waitForInitialEnd && isInitialEventsEndBookmark(ev.Object) {
						waitForInitialEnd = false
						if onUp != nil {
							onUp()
						}
					}
				}
				select {
				case ch <- ev:
				case <-stopCh:
					return
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return &observingWatch{ch: ch, stop: stop}
}

// ListKustomizations lists all Flux Kustomizations across all namespaces.
func (r *dynamicReader) ListKustomizations(ctx context.Context) ([]kustomization, error) {
	list, err := r.client.Resource(kustomizationGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list kustomizations: %w", err)
	}
	out := make([]kustomization, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, kustomizationFromUnstructured(&list.Items[i]))
	}
	return out, nil
}

// ListHelmReleases lists all Flux HelmReleases across all namespaces.
func (r *dynamicReader) ListHelmReleases(ctx context.Context) ([]helmRelease, error) {
	list, err := r.client.Resource(helmReleaseGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list helmreleases: %w", err)
	}
	out := make([]helmRelease, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, helmReleaseFromUnstructured(&list.Items[i]))
	}
	return out, nil
}

// GetGitRepository retrieves a specific Flux GitRepository by namespace and name.
func (r *dynamicReader) GetGitRepository(ctx context.Context, namespace, name string) (gitRepository, error) {
	u, err := r.client.Resource(gitRepositoryGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return gitRepository{}, fmt.Errorf("get gitrepository %s/%s: %w", namespace, name, err)
	}
	url, _, _ := unstructured.NestedString(u.Object, "spec", "url")
	return gitRepository{Name: name, Namespace: namespace, URL: url}, nil
}

// SourceRevision returns a Flux source's current synced revision from
// status.artifact.revision. The kind is the Kustomization's spec.sourceRef.kind
// (GitRepository/OCIRepository/Bucket/ExternalArtifact); an empty kind defaults to
// GitRepository, matching Flux's own default. This is the source HEAD a failing
// Kustomization's pinned lastAppliedRevision may lag behind.
func (r *dynamicReader) SourceRevision(ctx context.Context, kind, namespace, name string) (string, error) {
	if kind == "" {
		kind = "GitRepository"
	}
	gvr, ok := kindToGVR[kind]
	if !ok {
		return "", fmt.Errorf("unsupported source kind %q", kind)
	}
	u, err := r.client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get %s %s/%s: %w", kind, namespace, name, err)
	}
	rev, _, _ := unstructured.NestedString(u.Object, "status", "artifact", "revision")
	return rev, nil
}

// GetResource fetches one object by kind/namespace/name. The kind must be one the
// inspector knows (see kindToGVR).
//
// A read that returns no object comes back as a providers.LookupError wrapping the
// original API error (so apierrors.IsNotFound still works) and carrying the scopes this
// call actually completed plus what the negative established. That distinction is the
// point: the dynamic client 404s identically for "no object of that name" and "the API
// serves no such kind", and a cluster-wide List refused by RBAC never ran at all, so
// reporting all three as one NotFound is how a limit of the tool became a claim about
// the cluster (runlore#503).
func (r *dynamicReader) GetResource(ctx context.Context, kind, namespace, name string) (*unstructured.Unstructured, error) {
	gvr, ok := kindToGVR[kind]
	if !ok {
		return nil, &providers.LookupError{
			Lookup: providers.Lookup{Reason: providers.LookupUnresolvable},
			Err:    fmt.Errorf("unsupported kind %q", kind),
		}
	}
	lk := providers.Lookup{Reason: providers.LookupAbsent, Scopes: []string{namespace}}
	u, err := r.client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return u, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	// Namespace fallback. Flux objects usually live in flux-system, not the
	// namespace of the workload they manage — so a caller passing the workload's
	// namespace (e.g. an alert's "apps") would otherwise get a misleading NotFound
	// that reads as "the resource doesn't exist". Retry in flux-system, then search
	// all namespaces by name, before trusting the NotFound.
	if namespace != fluxSystemNamespace {
		lk.Scopes = append(lk.Scopes, fluxSystemNamespace)
		if u2, err2 := r.client.Resource(gvr).Namespace(fluxSystemNamespace).Get(ctx, name, metav1.GetOptions{}); err2 == nil {
			return u2, nil
		}
	}
	list, lerr := r.client.Resource(gvr).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	switch {
	case lerr == nil:
		lk.Scopes = append(lk.Scopes, providers.AllNamespaces)
		for i := range list.Items {
			if list.Items[i].GetName() == name {
				return &list.Items[i], nil
			}
		}
	case apierrors.IsForbidden(lerr):
		// The cluster-wide search never ran. Swallowing this (the old `if lerr == nil`)
		// is what let the answer claim a search of all namespaces that RBAC refused.
		lk.Reason = providers.LookupDenied
	case apierrors.IsNotFound(lerr):
		// A List against a SERVED resource returns an empty list, never a 404 — so a
		// 404 here means the API serves no such resource type. That is the one signal
		// separating "kind not served" from "object absent": both make the Get above
		// return a 404 that apierrors.IsNotFound reports identically, which is #503's
		// mechanism surviving on the SUPPORTED path.
		lk.Reason = providers.LookupKindNotServed
	}
	return nil, &providers.LookupError{Lookup: lk, Err: err}
}

// ListEvents returns recent Event lines for an object, filtered client-side by the
// involved object's name (and kind, when given). Each line is rendered as
// "<lastTimestamp> Type Reason(xN) Message" — mirroring the kube_events tool so a
// GitOps event carries the same WHEN + repeat-count context (RunLore G2): the
// timestamp lets the model correlate the event to a change/deploy time and (xN)
// shows a flapping reconcile. Timestamp/count are omitted when the API doesn't set them.
func (r *dynamicReader) ListEvents(ctx context.Context, namespace, name, kind string) ([]string, error) {
	// Filter server-side by the involved object and cap the result — a busy
	// namespace can hold thousands of events.
	opts := metav1.ListOptions{Limit: 100}
	if name != "" {
		opts.FieldSelector = "involvedObject.name=" + name
	}
	list, err := r.client.Resource(eventsGVR).Namespace(namespace).List(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	var out []string
	for i := range list.Items {
		o := list.Items[i].Object
		ioName, _, _ := unstructured.NestedString(o, "involvedObject", "name")
		if ioName != name {
			continue
		}
		if kind != "" {
			ioKind, _, _ := unstructured.NestedString(o, "involvedObject", "kind")
			if ioKind != "" && ioKind != kind {
				continue
			}
		}
		typ, _, _ := unstructured.NestedString(o, "type")
		reason, _, _ := unstructured.NestedString(o, "reason")
		msg, _, _ := unstructured.NestedString(o, "message")
		out = append(out, renderEventLine(o, typ, reason, msg))
	}
	return out, nil
}

// renderEventLine formats one Kubernetes Event as "<lastTimestamp> Type Reason(xN) Message",
// mirroring the kube_events tool (G2). The leading timestamp (RFC3339, UTC) comes from
// lastTimestamp, falling back to eventTime (the newer Events API field); it is omitted
// when neither is set. "(xN)" is appended only when count>1. This keeps GitOps inspector
// events consistent with kube_events, which already leads with WHEN and shows repeat counts.
func renderEventLine(o map[string]any, typ, reason, msg string) string {
	when := ""
	if ts := eventLastTime(o); !ts.IsZero() {
		when = ts.UTC().Format(time.RFC3339) + " "
	}
	count := ""
	if c := eventCount(o); c > 1 {
		count = fmt.Sprintf("(x%d)", c)
	}
	return fmt.Sprintf("%s%s %s%s %s", when, typ, reason, count, msg)
}

// eventLastTime returns an Event's most-recent occurrence time: lastTimestamp
// (core/v1 aggregated events), falling back to eventTime (events.k8s.io/v1). Zero
// when neither is present or parseable.
func eventLastTime(o map[string]any) time.Time {
	for _, field := range []string{"lastTimestamp", "eventTime"} {
		if s, _, _ := unstructured.NestedString(o, field); s != "" {
			if ts, err := time.Parse(time.RFC3339, s); err == nil {
				return ts
			}
		}
	}
	return time.Time{}
}

// eventCount returns an Event's occurrence count from the "count" field (unstructured
// decodes JSON numbers as int64 or float64). Zero when absent.
func eventCount(o map[string]any) int64 {
	switch c := o["count"].(type) {
	case int64:
		return c
	case float64:
		return int64(c)
	}
	return 0
}

// readyCondition returns the (status, reason, message) of the Ready condition.
func readyCondition(u *unstructured.Unstructured) (status, reason, message string) {
	conds, found, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	if !found {
		return "", "", ""
	}
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t == "Ready" {
			status, _ = m["status"].(string)
			reason, _ = m["reason"].(string)
			message, _ = m["message"].(string)
			return status, reason, message
		}
	}
	return "", "", ""
}

// readyTransitionTime returns the Ready condition's lastTransitionTime — the
// reconcile time, used as the Change.When fallback (RunLore B1). Zero if absent
// or unparseable.
func readyTransitionTime(u *unstructured.Unstructured) time.Time {
	conds, found, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	if !found {
		return time.Time{}
	}
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t == "Ready" {
			ltt, _ := m["lastTransitionTime"].(string)
			if ts, err := time.Parse(time.RFC3339, ltt); err == nil {
				return ts
			}
			return time.Time{}
		}
	}
	return time.Time{}
}

// trimForCache strips large, unused fields from watch objects before the
// informer stores them in memory: metadata.managedFields, the
// kubectl.kubernetes.io/last-applied-configuration annotation, and spec.values.
func trimForCache(obj any) (any, error) {
	switch v := obj.(type) {
	case *unstructured.Unstructured:
		return trimUnstructured(v), nil
	case cache.DeletedFinalStateUnknown:
		trimmed, err := trimForCache(v.Obj)
		if err != nil {
			return nil, err
		}
		v.Obj = trimmed
		return v, nil
	case *cache.DeletedFinalStateUnknown:
		if v == nil {
			return nil, nil
		}
		trimmed, err := trimForCache(v.Obj)
		if err != nil {
			return nil, err
		}
		cp := *v
		cp.Obj = trimmed
		return &cp, nil
	default:
		return obj, nil
	}
}

func trimUnstructured(u *unstructured.Unstructured) *unstructured.Unstructured {
	if u == nil || u.Object == nil {
		return u
	}
	root := maps.Clone(u.Object)
	if meta, ok := root["metadata"].(map[string]any); ok {
		metaCopy := maps.Clone(meta)
		delete(metaCopy, "managedFields")
		if anns, ok := metaCopy["annotations"].(map[string]any); ok {
			if _, has := anns[lastAppliedAnnotation]; has {
				annsCopy := maps.Clone(anns)
				delete(annsCopy, lastAppliedAnnotation)
				if len(annsCopy) == 0 {
					delete(metaCopy, "annotations")
				} else {
					metaCopy["annotations"] = annsCopy
				}
			}
		}
		root["metadata"] = metaCopy
	}
	if spec, ok := root["spec"].(map[string]any); ok {
		if _, has := spec["values"]; has {
			specCopy := maps.Clone(spec)
			delete(specCopy, "values")
			root["spec"] = specCopy
		}
	}
	return &unstructured.Unstructured{Object: root}
}

// watchResource watches a Flux GVR via a shared index informer built directly
// over a wrapped ListWatch so watch health tracks real stream liveness:
//   - List and Watch errors (including retriable 5xx/timeout errors that
//     client-go's Reflector retries internally) immediately mark the slot down
//     (or notFound when the CRD is absent).
//   - Only an open Watch stream (or the initial-events-end bookmark in
//     WatchList mode) marks the slot up, so list-only RBAC (watch 403) never
//     flips healthy, and quiet/0-object clusters recover on every reconnect.
//   - In-stream watch.Error events mark the slot down/notFound before being
//     forwarded to the reflector.
func watchResource[T any](
	ctx context.Context,
	client dynamic.Interface,
	gvr schema.GroupVersionResource,
	resyncPeriod time.Duration,
	conv func(*unstructured.Unstructured) T,
	report func(state watchSlotState),
) (<-chan T, error) {
	reportErr := func(err error) {
		if ctx.Err() != nil || report == nil {
			return
		}
		if isCRDNotFound(err) {
			report(slotNotFound)
			return
		}
		report(slotDown)
	}
	reportUp := func() {
		if ctx.Err() != nil || report == nil {
			return
		}
		report(slotUp)
	}

	listFn := func(callCtx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
		obj, err := client.Resource(gvr).Namespace(metav1.NamespaceAll).List(callCtx, opts)
		if err != nil {
			reportErr(err)
			return nil, err
		}
		return obj, nil
	}
	watchFn := func(callCtx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
		w, err := client.Resource(gvr).Namespace(metav1.NamespaceAll).Watch(callCtx, opts)
		if err != nil {
			reportErr(err)
			return nil, err
		}
		if w == nil {
			return nil, nil
		}
		waitForInitialEnd := opts.SendInitialEvents != nil && *opts.SendInitialEvents
		if !waitForInitialEnd {
			reportUp()
		}
		return newObservingWatch(ctx, w, waitForInitialEnd, reportUp, reportErr), nil
	}

	lw := cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
		ListWithContextFunc:  listFn,
		WatchFuncWithContext: watchFn,
	}, client)

	informer := cache.NewSharedIndexInformerWithOptions(
		lw,
		&unstructured.Unstructured{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod:      resyncPeriod,
			Indexers:          cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
			ObjectDescription: gvr.String(),
		},
	)

	if err := informer.SetTransform(trimForCache); err != nil {
		return nil, fmt.Errorf("set cache transform: %w", err)
	}

	if err := informer.SetWatchErrorHandlerWithContext(func(wctx context.Context, ref *cache.Reflector, err error) {
		reportErr(err)
		cache.DefaultWatchErrorHandler(wctx, ref, err)
	}); err != nil {
		return nil, fmt.Errorf("set watch error handler: %w", err)
	}

	out := make(chan T, 128)
	send := func(obj any) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok || ctx.Err() != nil {
			return
		}
		select {
		case out <- conv(u):
		case <-ctx.Done():
		default: // never block the informer; drop under backpressure
		}
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { send(obj) },
		UpdateFunc: func(_, newObj any) { send(newObj) },
	}); err != nil {
		return nil, fmt.Errorf("add event handler: %w", err)
	}

	go func() {
		defer close(out)
		informer.RunWithContext(ctx)
	}()
	return out, nil
}

// WatchKustomizations watches all Kustomizations and forwards each add/update as a
// KustomizationEvent. The channel closes when ctx is done.
func (r *dynamicReader) WatchKustomizations(ctx context.Context) (<-chan KustomizationEvent, error) {
	gen := r.registerWatchSlot(kustomizationGVR.Resource)
	return watchResource(
		ctx,
		r.client,
		kustomizationGVR,
		r.resyncPeriod,
		func(u *unstructured.Unstructured) KustomizationEvent {
			return KustomizationEvent{Kustomization: kustomizationFromUnstructured(u)}
		},
		func(state watchSlotState) { r.reportWatch(kustomizationGVR.Resource, gen, state) },
	)
}

// WatchHelmReleases watches all HelmReleases and forwards each add/update as a
// HelmReleaseEvent. The channel closes when ctx is done. A HelmRelease that never
// installs or upgrades (image pull failures, failed hooks, exhausted retries) goes
// Ready=False without any Kustomization flipping, so it is invisible to the
// Kustomization watch — this closes that gap (runlore#306).
func (r *dynamicReader) WatchHelmReleases(ctx context.Context) (<-chan HelmReleaseEvent, error) {
	gen := r.registerWatchSlot(helmReleaseGVR.Resource)
	return watchResource(
		ctx,
		r.client,
		helmReleaseGVR,
		r.resyncPeriod,
		func(u *unstructured.Unstructured) HelmReleaseEvent {
			return HelmReleaseEvent{HelmRelease: helmReleaseFromUnstructured(u)}
		},
		func(state watchSlotState) { r.reportWatch(helmReleaseGVR.Resource, gen, state) },
	)
}

// kustomizationFromUnstructured maps an unstructured Kustomization object to the
// minimal kustomization type.
func kustomizationFromUnstructured(u *unstructured.Unstructured) kustomization {
	path, _, _ := unstructured.NestedString(u.Object, "spec", "path")
	targetNS, _, _ := unstructured.NestedString(u.Object, "spec", "targetNamespace")
	srcKind, _, _ := unstructured.NestedString(u.Object, "spec", "sourceRef", "kind")
	srcName, _, _ := unstructured.NestedString(u.Object, "spec", "sourceRef", "name")
	srcNamespace, _, _ := unstructured.NestedString(u.Object, "spec", "sourceRef", "namespace")
	rev, _, _ := unstructured.NestedString(u.Object, "status", "lastAppliedRevision")
	namespace := u.GetNamespace()
	if srcNamespace == "" {
		srcNamespace = namespace // sourceRef.namespace defaults to the Kustomization namespace
	}
	readyStatus, readyReason, readyMessage := readyCondition(u)
	return kustomization{
		Name:            u.GetName(),
		Namespace:       namespace,
		Path:            path,
		TargetNamespace: targetNS,
		SourceKind:      srcKind,
		SourceName:      srcName,
		SourceNamespace: srcNamespace,
		Revision:        rev,
		ReadyStatus:     readyStatus,
		ReadyReason:     readyReason,
		ReadyMessage:    readyMessage,
		ReadyTime:       readyTransitionTime(u),
	}
}

// helmReleaseFromUnstructured maps an unstructured HelmRelease to the minimal
// helmRelease type the failure watcher and status lister need.
func helmReleaseFromUnstructured(u *unstructured.Unstructured) helmRelease {
	targetNS, _, _ := unstructured.NestedString(u.Object, "spec", "targetNamespace")
	status, reason, message := readyCondition(u)
	return helmRelease{
		Name:            u.GetName(),
		Namespace:       u.GetNamespace(),
		TargetNamespace: targetNS,
		ReadyStatus:     status,
		ReadyReason:     reason,
		ReadyMessage:    message,
		ReadyTime:       readyTransitionTime(u),
	}
}
