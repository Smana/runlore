// SPDX-License-Identifier: Apache-2.0

package argocd

import (
	"context"
	"fmt"
	"log/slog"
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

// applicationGVR is the Argo CD Application resource.
var applicationGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

// kindToGVR maps the Argo CD Kinds this provider can resolve to their GVR. Argo CD
// models everything it deploys as one Application, so the map has a single entry —
// but it is a map, and the accessors below derive from it, so the investigation
// tools and the chart's RBAC track this provider instead of restating it. See
// flux.GitOpsKinds for the drift that motivated the shape.
var kindToGVR = map[string]schema.GroupVersionResource{"Application": applicationGVR}

// GitOpsKinds returns, sorted, every Argo CD Kind this provider can resolve.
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

// eventsGVR is the core v1 Events resource (for ListEvents).
var eventsGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "events"}

// sendTimeout bounds how long the informer handler blocks waiting for the
// consumer to drain a watch event before giving up. It is large enough to ride
// out a transient consumer stall (so we don't silently drop a failure event on a
// burst) yet finite, so a wedged consumer can never block the shared informer
// indefinitely.
const sendTimeout = 5 * time.Second

// lastAppliedAnnotation is stripped from cached watch objects to keep informer
// memory bounded across many clusters.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// WatchState reports whether a cluster's GitOps watch is healthy.
type WatchState func(up bool)

// dynamicReader reads Argo CD Applications as unstructured objects.
type dynamicReader struct {
	client       dynamic.Interface
	onState      WatchState
	resyncPeriod time.Duration
	watchMu      sync.Mutex
	watchGen     uint64
}

// NewDynamicReader builds a Reader backed by a client-go dynamic client.
func NewDynamicReader(client dynamic.Interface) Reader {
	return NewDynamicReaderWithWatchState(client, nil)
}

// NewDynamicReaderWithWatchState builds a Reader backed by a client-go dynamic
// client and reports watch health changes to onState.
func NewDynamicReaderWithWatchState(client dynamic.Interface, onState WatchState) Reader {
	return &dynamicReader{
		client:       client,
		onState:      onState,
		resyncPeriod: 10 * time.Minute,
	}
}

func (r *dynamicReader) registerWatch() uint64 {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	r.watchGen++
	gen := r.watchGen
	if r.onState != nil {
		r.onState(false)
	}
	return gen
}

func (r *dynamicReader) reportWatch(gen uint64, up bool) {
	if r.onState == nil {
		return
	}
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	if r.watchGen != gen {
		return
	}
	r.onState(up)
}

// ListApplications lists all Argo CD Applications across all namespaces.
func (r *dynamicReader) ListApplications(ctx context.Context) ([]application, error) {
	list, err := r.client.Resource(applicationGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list applications: %w", err)
	}
	out := make([]application, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, applicationFromUnstructured(&list.Items[i]))
	}
	return out, nil
}

// GetApplication fetches one Application as unstructured. Argo Applications usually
// live in the argocd namespace, not the workload's; if the caller passes the
// workload's namespace and the app isn't there, fall back to a name search across all
// namespaces before trusting the NotFound.
//
// A read that returns no object comes back as a providers.LookupError carrying the
// scopes this call actually completed and what the negative established. Note what is
// NOT among those scopes: Argo CD has no flux-system convention and this reader never
// looks there, so nothing downstream may claim it did — the reply it feeds used to name
// flux-system unconditionally, on every engine (runlore#503).
func (r *dynamicReader) GetApplication(ctx context.Context, namespace, name string) (*unstructured.Unstructured, error) {
	lk := providers.Lookup{Reason: providers.LookupAbsent, Scopes: []string{namespace}}
	u, err := r.client.Resource(applicationGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return u, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	list, lerr := r.client.Resource(applicationGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	switch {
	case lerr == nil:
		lk.Scopes = append(lk.Scopes, providers.AllNamespaces)
		for i := range list.Items {
			if list.Items[i].GetName() == name {
				return &list.Items[i], nil
			}
		}
	case apierrors.IsForbidden(lerr):
		// The cluster-wide search never ran; the old `if lerr == nil` swallowed that and
		// let the answer claim a search RBAC had refused.
		lk.Reason = providers.LookupDenied
	case apierrors.IsNotFound(lerr):
		// A List against a served resource returns an empty list, never a 404, so a 404
		// here means the Application CRD is not served — an Argo CD tool pointed at a
		// cluster without Argo CD, which is not evidence about the named object.
		lk.Reason = providers.LookupKindNotServed
	}
	return nil, &providers.LookupError{Lookup: lk, Err: err}
}

// ListEvents returns recent Event lines for an involved object, filtered by name
// (server-side) + kind (client-side). Each line is rendered as
// "<lastTimestamp> Type Reason(xN) Message" — mirroring the kube_events tool so a
// GitOps event carries the same WHEN + repeat-count context (RunLore G2).
// Timestamp/count are omitted when the API doesn't set them.
func (r *dynamicReader) ListEvents(ctx context.Context, namespace, name, kind string) ([]string, error) {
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
		if n, _, _ := unstructured.NestedString(o, "involvedObject", "name"); n != name {
			continue
		}
		if kind != "" {
			if k, _, _ := unstructured.NestedString(o, "involvedObject", "kind"); k != "" && k != kind {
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
// when neither is set. "(xN)" is appended only when count>1.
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

// trimForCache strips large, unused fields from watch objects before the
// informer stores them in memory: metadata.managedFields, the
// kubectl.kubernetes.io/last-applied-configuration annotation, spec.values,
// spec.source.helm.values, and spec.sources[].helm.values.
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

func trimSourceHelmValues(src map[string]any) (map[string]any, bool) {
	helm, ok := src["helm"].(map[string]any)
	if !ok {
		return src, false
	}
	if _, has := helm["values"]; !has {
		return src, false
	}
	srcCopy := maps.Clone(src)
	helmCopy := maps.Clone(helm)
	delete(helmCopy, "values")
	if len(helmCopy) == 0 {
		delete(srcCopy, "helm")
	} else {
		srcCopy["helm"] = helmCopy
	}
	return srcCopy, true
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
		var specCopy map[string]any
		ensureSpecCopy := func() map[string]any {
			if specCopy == nil {
				specCopy = maps.Clone(spec)
			}
			return specCopy
		}
		if _, has := spec["values"]; has {
			delete(ensureSpecCopy(), "values")
		}
		if src, ok := spec["source"].(map[string]any); ok {
			if trimmed, changed := trimSourceHelmValues(src); changed {
				ensureSpecCopy()["source"] = trimmed
			}
		}
		if sources, ok := spec["sources"].([]any); ok {
			var sourcesCopy []any
			for i, item := range sources {
				src, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if trimmed, changed := trimSourceHelmValues(src); changed {
					if sourcesCopy == nil {
						sourcesCopy = slices.Clone(sources)
					}
					sourcesCopy[i] = trimmed
				}
			}
			if sourcesCopy != nil {
				ensureSpecCopy()["sources"] = sourcesCopy
			}
		}
		if specCopy != nil {
			root["spec"] = specCopy
		}
	}
	return &unstructured.Unstructured{Object: root}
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

// WatchApplications watches all Applications via a shared index informer built
// directly over a wrapped ListWatch so watch health tracks real stream liveness:
//   - List and Watch errors (including retriable 5xx/timeout errors that
//     client-go's Reflector retries internally) immediately mark watch_up down.
//   - Only an open Watch stream (or the initial-events-end bookmark in
//     WatchList mode) marks watch_up healthy, so list-only RBAC (watch 403)
//     never flips healthy, and quiet/0-object clusters recover on reconnect.
//   - In-stream watch.Error events mark watch_up down before being forwarded.
func (r *dynamicReader) WatchApplications(ctx context.Context) (<-chan ApplicationEvent, error) {
	gen := r.registerWatch()
	reportErr := func(error) {
		if ctx.Err() == nil {
			r.reportWatch(gen, false)
		}
	}
	reportUp := func() {
		if ctx.Err() == nil {
			r.reportWatch(gen, true)
		}
	}

	listFn := func(callCtx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
		obj, err := r.client.Resource(applicationGVR).Namespace(metav1.NamespaceAll).List(callCtx, opts)
		if err != nil {
			reportErr(err)
			return nil, err
		}
		return obj, nil
	}
	watchFn := func(callCtx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
		w, err := r.client.Resource(applicationGVR).Namespace(metav1.NamespaceAll).Watch(callCtx, opts)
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
	}, r.client)

	informer := cache.NewSharedIndexInformerWithOptions(
		lw,
		&unstructured.Unstructured{},
		cache.SharedIndexInformerOptions{
			ResyncPeriod:      r.resyncPeriod,
			Indexers:          cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
			ObjectDescription: applicationGVR.String(),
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

	out := make(chan ApplicationEvent, 128)
	send := func(obj any) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok || ctx.Err() != nil {
			return
		}
		ev := ApplicationEvent{Application: applicationFromUnstructured(u)}
		sendEvent(ctx, out, ev)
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

// sendEvent forwards a watch event to out with a BOUNDED block. A full channel no
// longer means an instant silent drop (the old `default:` branch): we wait up to
// sendTimeout for the consumer to drain, so a transient burst doesn't lose a
// failure event. If the consumer is wedged past the timeout we give up and log —
// the shared informer must never be blocked indefinitely. ctx cancellation returns
// immediately.
func sendEvent(ctx context.Context, out chan<- ApplicationEvent, ev ApplicationEvent) {
	timer := time.NewTimer(sendTimeout)
	defer timer.Stop()
	select {
	case out <- ev:
	case <-ctx.Done():
	case <-timer.C:
		slog.Warn("argocd: dropped watch event (consumer backpressure)",
			"application", ev.Application.Namespace+"/"+ev.Application.Name,
			"timeout", sendTimeout)
	}
}

// applicationFromUnstructured maps an unstructured Application to the minimal type.
// It supports both the single-source schema (spec.source) and the multi-source
// schema (spec.sources[]); see appSources for the revisions of each.
func applicationFromUnstructured(u *unstructured.Unstructured) application {
	destNS, _, _ := unstructured.NestedString(u.Object, "spec", "destination", "namespace")
	syncStatus, _, _ := unstructured.NestedString(u.Object, "status", "sync", "status")
	health, _, _ := unstructured.NestedString(u.Object, "status", "health", "status")
	phase, _, _ := unstructured.NestedString(u.Object, "status", "operationState", "phase")
	msg, _, _ := unstructured.NestedString(u.Object, "status", "operationState", "message")
	return application{
		Name:           u.GetName(),
		Namespace:      u.GetNamespace(),
		DestNamespace:  destNS,
		Sources:        appSources(u),
		DeployedAt:     lastDeployedAt(u),
		HealthStatus:   health,
		SyncStatus:     syncStatus,
		OperationPhase: phase,
		Message:        msg,
	}
}

// lastDeployedAt returns the deploy time of the latest status.history entry — the
// moment Argo CD applied the current revision — parsed from RFC3339. Zero when
// there is no history or the field is absent/unparseable (RunLore B1).
func lastDeployedAt(u *unstructured.Unstructured) time.Time {
	hist, found, _ := unstructured.NestedSlice(u.Object, "status", "history")
	if !found || len(hist) == 0 {
		return time.Time{}
	}
	m, ok := hist[len(hist)-1].(map[string]any)
	if !ok {
		return time.Time{}
	}
	ts, _ := m["deployedAt"].(string)
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t
	}
	return time.Time{}
}

// sourceRepoPath returns the repoURL + path of the Application's source: the
// FIRST entry of spec.sources[] when set, else spec.source.
func sourceRepoPath(u *unstructured.Unstructured) (repoURL, path string) {
	if first, ok := firstSourceMap(u, "spec", "sources"); ok {
		repoURL, _ = first["repoURL"].(string)
		path, _ = first["path"].(string)
		return repoURL, path
	}
	repoURL, _, _ = unstructured.NestedString(u.Object, "spec", "source", "repoURL")
	path, _, _ = unstructured.NestedString(u.Object, "spec", "source", "path")
	return repoURL, path
}

// firstSourceMap returns the first element of an object-array field (e.g.
// spec.sources) as a map, or ok=false when absent/empty.
func firstSourceMap(u *unstructured.Unstructured, fields ...string) (map[string]any, bool) {
	s, found, _ := unstructured.NestedSlice(u.Object, fields...)
	if !found || len(s) == 0 {
		return nil, false
	}
	m, ok := s[0].(map[string]any)
	return m, ok
}
