// SPDX-License-Identifier: Apache-2.0

// Package cluster reads Kubernetes pod logs for investigation (read-only) via the
// client-go CoreV1 GetLogs API. It backs the controller_logs tool, which surfaces
// why a Flux controller failed to reconcile a source/object.
package cluster

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

const (
	maxPods   = 5   // bound the fan-out across matching pods
	tailLines = 300 // per-pod tail cap (bounded fetch)
	// maxLogLineBytes keeps one line from filling the tool output and pushing the
	// lines after it out.
	maxLogLineBytes = 8 << 10
)

// Reader reads pod logs via a client-go clientset (read-only).
type Reader struct{ client kubernetes.Interface }

// New builds a log Reader from a clientset.
func New(client kubernetes.Interface) *Reader { return &Reader{client: client} }

var _ providers.LogReader = (*Reader)(nil)

// defaultContainerAnnotation names the pod's primary (app) container; kubectl sets
// it so `kubectl logs` picks the app over an injected sidecar. We honor it to read
// the app container FIRST (its logs are the ones an investigation wants).
const defaultContainerAnnotation = "kubectl.kubernetes.io/default-container"

// PodLogs returns recent log lines from up to maxPods pods selected by q, bounded to
// the last q.SinceMinutes. When q.Previous is true it reads each pod's last-terminated
// container (the crash output of a CrashLoopBackOff) instead of the running one. Each
// line is prefixed with "<pod>/<container>". Best-effort: a container whose log stream
// fails still emits a marker line, and every line that stands for something unread
// carries why in Gap. A refused read is returned as an error: pods/log is granted per
// namespace, so no container of it can be read.
//
// B6 (CORE-706): every container of a pod is read explicitly. The old code set no
// Container in PodLogOptions, and the Kubernetes API REJECTS a log request on a pod
// with more than one container ("a container name must be specified…"); that error
// was swallowed, so every pod with an istio/linkerd/cloudsql sidecar silently
// yielded nothing.
func (r *Reader) PodLogs(ctx context.Context, q providers.PodLogQuery) (providers.LogResult, error) {
	pods, err := r.client.CoreV1().Pods(q.Namespace).List(ctx, metav1.ListOptions{LabelSelector: q.LabelSelector})
	if err != nil {
		return nil, fmt.Errorf("list pods (%s/%s): %w", q.Namespace, q.LabelSelector, err)
	}
	var since *int64
	if q.SinceMinutes > 0 {
		s := int64(q.SinceMinutes) * 60
		since = &s
	}
	var out providers.LogResult
	for i := range pods.Items {
		if i >= maxPods {
			// The fan-out cap bound silently before: the model saw N pods' logs with no
			// signal that more matched, so it could wrongly conclude a selector was
			// fully covered. Emit a sentinel naming the shortfall so it narrows instead.
			out = append(out, providers.LogLine{
				Message: fmt.Sprintf("… %d more pods not shown (fan-out capped at %d) — narrow the selector to see the rest", len(pods.Items)-maxPods, maxPods),
				Gap:     fmt.Sprintf("only %d of %d pods read", maxPods, len(pods.Items)),
			})
			break
		}
		pod := &pods.Items[i]
		containers := containerOrder(pod, q.Container)
		if len(containers) == 0 {
			continue // a pod with no containers in spec (shouldn't happen) has nothing to read
		}
		// Split the per-pod tail budget across the pod's containers so a multi-
		// container pod doesn't blow the bound; at least 1 line each.
		tail := int64(tailLines) / int64(len(containers))
		if tail < 1 {
			tail = 1
		}
		for _, c := range containers {
			// Timestamps: the kubelet prefixes each line with RFC3339Nano; we parse it
			// into LogLine.Time so the renderer can show WHEN a line was emitted (the
			// signal that correlates a crash to a change/event time).
			stream, err := r.client.CoreV1().Pods(q.Namespace).
				GetLogs(pod.Name, &corev1.PodLogOptions{Container: c, SinceSeconds: since, TailLines: &tail, Previous: q.Previous, Timestamps: true}).
				Stream(ctx)
			if apierrors.IsForbidden(err) {
				return nil, fmt.Errorf("read logs (%s/%s): %w", q.Namespace, pod.Name, err)
			}
			if err != nil {
				// A tool error is missing data, not silence: surface it as a marker
				// line so the model knows this container's logs were unavailable.
				line := providers.LogLine{Message: fmt.Sprintf("%s/%s: log stream failed: %v", pod.Name, c, err)}
				if !noLogToRead(err) {
					line.Gap = fmt.Sprintf("log of %s/%s unread: %v", pod.Name, c, err)
				}
				out = append(out, line)
				continue
			}
			out = append(out, readLogLines(stream, pod.Name+"/"+c)...)
			_ = stream.Close()
		}
	}
	return out, nil
}

// noLogToRead reports the refusals that mean there is no log yet, or none from a
// previous run: nothing was left unread.
func noLogToRead(err error) bool {
	msg := err.Error()
	return apierrors.IsBadRequest(err) && (strings.Contains(msg, "is waiting to start") ||
		strings.Contains(msg, "previous terminated container"))
}

// readLogLines reads a container's log to its end. A line over maxLogLineBytes is
// cut and the lines after it are still read.
func readLogLines(r io.Reader, source string) providers.LogResult {
	var out providers.LogResult
	br := bufio.NewReader(r)
	var line []byte
	cut := false
	for {
		part, more, err := br.ReadLine()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				out = append(out, providers.LogLine{
					Message: fmt.Sprintf("%s: log stream broke: %v", source, err),
					Gap:     fmt.Sprintf("log of %s read in part: %v", source, err),
				})
			}
			return out
		}
		keep := min(len(part), maxLogLineBytes-len(line))
		cut = cut || keep < len(part)
		line = append(line, part[:keep]...)
		if more {
			continue
		}
		ts, msg := splitLogTimestamp(strings.ToValidUTF8(string(line), ""))
		l := providers.LogLine{Time: ts, Message: source + ": " + msg}
		if cut {
			l.Message = source + ": " + redact.CutLine(msg) + " … [line cut]"
			l.Gap = fmt.Sprintf("a line of %s cut at %d bytes", source, maxLogLineBytes)
		}
		out = append(out, l)
		line, cut = line[:0], false
	}
}

// containerOrder returns the container names to read for a pod. When q.Container is
// set it scopes to that one; otherwise it returns the app containers, with the
// default-container (the app, per the kubectl annotation) moved first so its logs
// lead, and the init containers — ahead of them while the pod is not initialised,
// since the app has not run yet. A pod's own container ordering is otherwise preserved.
func containerOrder(pod *corev1.Pod, only string) []string {
	if only != "" {
		return []string{only}
	}
	names := make([]string, 0, len(pod.Spec.Containers))
	for _, c := range pod.Spec.Containers {
		names = append(names, c.Name)
	}
	if def := pod.Annotations[defaultContainerAnnotation]; def != "" {
		for i, n := range names {
			if n == def && i > 0 {
				names = append([]string{def}, append(names[:i:i], names[i+1:]...)...)
				break
			}
		}
	}
	inits := make([]string, 0, len(pod.Spec.InitContainers))
	for _, c := range pod.Spec.InitContainers {
		inits = append(inits, c.Name)
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodInitialized && c.Status == corev1.ConditionFalse {
			return append(inits, names...)
		}
	}
	return append(names, inits...)
}

// splitLogTimestamp splits the RFC3339Nano prefix that PodLogOptions.Timestamps
// adds to each line into a time plus the bare message. A line without a parseable
// prefix (a fake client, a malformed line) is returned untouched with a zero time,
// so callers never lose content.
func splitLogTimestamp(line string) (time.Time, string) {
	prefix, rest, found := strings.Cut(line, " ")
	if !found {
		prefix, rest = line, ""
	}
	ts, err := time.Parse(time.RFC3339Nano, prefix)
	if err != nil {
		return time.Time{}, line
	}
	return ts, rest
}

var _ providers.KubeReader = (*Reader)(nil)

// PodStatuses returns pod health in a namespace (optional label selector), with
// per-container waiting/terminated reasons — surfacing pod-level failures
// (CreateContainerConfigError, ImagePullBackOff, CrashLoopBackOff) that never
// reach logs because the container never started. Unhealthy pods sort first.
func (r *Reader) PodStatuses(ctx context.Context, namespace, labelSelector string) ([]providers.PodStatus, error) {
	pods, err := r.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, fmt.Errorf("list pods (%s): %w", namespace, err)
	}
	out := make([]providers.PodStatus, 0, len(pods.Items))
	for i := range pods.Items {
		out = append(out, podStatus(&pods.Items[i]))
	}
	sort.SliceStable(out, func(i, j int) bool { return !out[i].Healthy && out[j].Healthy })
	return out, nil
}

func podStatus(p *corev1.Pod) providers.PodStatus {
	// PodIP/NodeName/HostIP are already on the object — surfacing them lets the model
	// bridge a network_drops IP back to this pod at zero extra API cost (B8, CORE-707).
	ps := providers.PodStatus{
		Name:        p.Name,
		Phase:       string(p.Status.Phase),
		PodIP:       p.Status.PodIP,
		NodeName:    p.Spec.NodeName,
		HostIP:      p.Status.HostIP,
		CreatedAt:   p.CreationTimestamp.Time, // pod age anchor (K1)
		Terminating: p.DeletionTimestamp != nil,
	}
	// Container memory limits (from the spec) — needed to tie an OOMKill to the limit.
	memLimit := map[string]string{}
	addLimits := func(cs []corev1.Container) {
		for _, c := range cs {
			if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
				memLimit[c.Name] = q.String()
			}
		}
	}
	addLimits(p.Spec.InitContainers)
	addLimits(p.Spec.Containers)
	ready, total := 0, 0
	collect := func(cs []corev1.ContainerStatus) {
		for _, c := range cs {
			total++
			if c.Ready {
				ready++
			}
			// Restarts (K1): sum RestartCount across containers — the pod-level
			// count of how many times a container has looped. Track the most-recent
			// last-termination window so a crash loop has a start/finish time.
			ps.Restarts += int(c.RestartCount)
			if lt := c.LastTerminationState.Terminated; lt != nil {
				if lt.FinishedAt.After(ps.LastTerminatedFinished) {
					ps.LastTerminatedStarted = lt.StartedAt.Time
					ps.LastTerminatedFinished = lt.FinishedAt.Time
				}
			}
			oom := false
			switch {
			case c.State.Waiting != nil && c.State.Waiting.Reason != "" && c.State.Waiting.Reason != "ContainerCreating" && c.State.Waiting.Reason != "PodInitializing":
				msg := fmt.Sprintf("%s: %s: %s", c.Name, c.State.Waiting.Reason, c.State.Waiting.Message)
				// A waiting (e.g. CrashLoopBackOff) container hides WHY it died — the
				// reason/exit code live in the LAST termination (e.g. OOMKilled, exit 137).
				if lt := c.LastTerminationState.Terminated; lt != nil && lt.Reason != "" {
					msg += fmt.Sprintf(" [last termination: %s (exit %d)]", lt.Reason, lt.ExitCode)
					oom = lt.Reason == "OOMKilled"
				}
				ps.Reasons = append(ps.Reasons, msg)
			case c.State.Terminated != nil && c.State.Terminated.Reason != "" && c.State.Terminated.Reason != "Completed":
				ps.Reasons = append(ps.Reasons, fmt.Sprintf("%s: %s (exit %d): %s", c.Name, c.State.Terminated.Reason, c.State.Terminated.ExitCode, c.State.Terminated.Message))
				oom = c.State.Terminated.Reason == "OOMKilled"
			}
			if oom {
				if lim, ok := memLimit[c.Name]; ok {
					ps.Reasons = append(ps.Reasons, fmt.Sprintf("%s: memory limit %s (OOMKilled ⇒ limit likely too low for the workload)", c.Name, lim))
				}
			}
		}
	}
	// Why the pod as a whole was evicted or cannot be placed: no container says it.
	if p.Status.Reason != "" {
		ps.Reasons = append(ps.Reasons, fmt.Sprintf("pod: %s: %s", p.Status.Reason, p.Status.Message))
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			ps.Reasons = append(ps.Reasons, fmt.Sprintf("pod: %s: %s", c.Reason, c.Message))
		}
	}
	collect(p.Status.InitContainerStatuses)
	collect(p.Status.ContainerStatuses)
	ps.Ready = fmt.Sprintf("%d/%d", ready, total)
	// A completed pod's containers are no longer ready, and that is not a failure.
	ps.Healthy = len(ps.Reasons) == 0 &&
		(p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodRunning && ready == total)
	return ps
}

// eventPageLimit is the per-page fetch size; eventMaxPages bounds the total pages
// walked, so a busy namespace can't unbound the fetch.
const (
	eventPageLimit = 200
	eventMaxPages  = 10
)

var _ providers.EventWindower = (*Reader)(nil)

// Events returns recent Events in a namespace (optionally for one object,
// optionally Warning-only), most-recent first. It is EventsSince with no time
// window — kept for the KubeReader interface and existing callers.
func (r *Reader) Events(ctx context.Context, namespace, objectName string, warnOnly bool) ([]providers.KubeEvent, error) {
	return r.EventsSince(ctx, namespace, objectName, warnOnly, 0)
}

// EventsSince returns recent Events in a namespace, dropping any older than
// sinceMinutes (0 = no lower bound), most-recent first.
//
// K2: the API server does not list events by time, and they are only sorted
// newest-first AFTER fetching — so in a busy namespace the newest events can sit
// on any page. Every page is walked (bounded by eventMaxPages), window or not.
func (r *Reader) EventsSince(ctx context.Context, namespace, objectName string, warnOnly bool, sinceMinutes int) ([]providers.KubeEvent, error) {
	var cutoff time.Time
	if sinceMinutes > 0 {
		cutoff = time.Now().Add(-time.Duration(sinceMinutes) * time.Minute)
	}
	// Carry each kept event's timestamp alongside it: warnOnly / window filtering
	// makes the kept slice shorter than the fetched items, so the sort must not
	// index back into the raw list (the indices diverge and ordering would read
	// the wrong events' timestamps).
	type timedEvent struct {
		ev providers.KubeEvent
		at time.Time
	}
	var kept []timedEvent

	var selectors []string
	if objectName != "" {
		selectors = append(selectors, "involvedObject.name="+objectName)
	}
	if warnOnly {
		// Selected by the API server, so Normal events cannot fill the pages.
		selectors = append(selectors, "type="+corev1.EventTypeWarning)
	}
	opts := metav1.ListOptions{Limit: eventPageLimit, FieldSelector: strings.Join(selectors, ",")}
	read, capped := 0, false
	for page := 0; page < eventMaxPages; page++ {
		list, err := r.client.CoreV1().Events(namespace).List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("list events (%s): %w", namespace, err)
		}
		for i := range list.Items {
			e := &list.Items[i]
			if warnOnly && e.Type != corev1.EventTypeWarning {
				continue
			}
			at := eventTime(e)
			if !cutoff.IsZero() && at.Before(cutoff) {
				continue // outside the window
			}
			count := e.Count
			if e.Series != nil {
				count = max(count, e.Series.Count)
			}
			kept = append(kept, timedEvent{
				ev: providers.KubeEvent{
					Type:     e.Type,
					Reason:   e.Reason,
					Object:   e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name,
					Source:   cmp.Or(e.Source.Component, e.ReportingController),
					Message:  e.Message,
					Count:    count,
					LastSeen: at,
				},
				at: at,
			})
		}
		read += len(list.Items)
		capped = list.Continue != ""
		if !capped {
			break // last page
		}
		opts.Continue = list.Continue
	}

	sort.SliceStable(kept, func(i, j int) bool { return kept[i].at.After(kept[j].at) })
	out := make([]providers.KubeEvent, len(kept))
	for i := range kept {
		out[i] = kept[i].ev
	}
	if capped {
		return out, fmt.Errorf("%w (%d read)", providers.ErrEventsCapped, read)
	}
	return out, nil
}

// eventTime is when the event last fired: the latest of its three clocks. A
// repeating events.k8s.io event leaves LastTimestamp empty and keeps EventTime at
// the first sighting, so only its series says that it is still happening.
func eventTime(e *corev1.Event) time.Time {
	at := e.LastTimestamp.Time
	if e.EventTime.After(at) {
		at = e.EventTime.Time
	}
	if e.Series != nil && e.Series.LastObservedTime.After(at) {
		at = e.Series.LastObservedTime.Time
	}
	return at
}

// AnyNode returns the providerID and region label of one arbitrary Ready node.
//
// It exists for cloud-identity resolution: a GKE node's spec.providerID names the
// project and zone the cluster runs in, which is the fallback for a metadata server
// that does not proxy the cluster attributes to Pods. Nothing about it is
// Kubernetes-specific beyond the two fields, and it deliberately returns them RAW
// rather than a resolved (project, location) pair — parsing "gce://PROJECT/ZONE/INSTANCE"
// is the cloud provider's knowledge, and putting it here would leave that knowledge
// orphaned in this package when the provider-side fallback is eventually removed.
//
// Limit(1) because any node answers: every node of a cluster carries the same project,
// and the region label is the same on every node of a regional cluster. Ready nodes are
// preferred by filtering nothing and taking what the API returns — a NotReady node's
// providerID is still accurate, and being selective here would trade a correct answer
// for an empty one on a cluster in trouble, which is when this runs.
func (r *Reader) AnyNode(ctx context.Context) (providerID, region string, err error) {
	list, err := r.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		return "", "", err
	}
	if len(list.Items) == 0 {
		return "", "", fmt.Errorf("cluster: no nodes visible")
	}
	n := list.Items[0]
	return n.Spec.ProviderID, n.Labels["topology.kubernetes.io/region"], nil
}
