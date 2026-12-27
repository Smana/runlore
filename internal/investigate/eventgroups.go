// SPDX-License-Identifier: Apache-2.0

package investigate

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

// The ranks of an event group, most telling first.
const (
	rankFailure = iota
	rankWarning // a warning reason nobody listed: never ranked below the noise
	rankPolicy
	rankNormal
)

// failureReasons are the warning reasons that show a pod, a node, a volume or
// scheduling failing.
var failureReasons = map[string]bool{
	// Pods and their containers.
	"BackOff": true, "Failed": true, "Unhealthy": true, "Evicted": true, "Preempted": true,
	"Preempting": true, "ErrImagePull": true, "ImagePullBackOff": true, "ErrImageNeverPull": true,
	"InspectFailed": true, "FailedCreate": true, "FailedCreatePodContainer": true,
	"FailedCreatePodSandBox": true, "FailedKillPod": true, "FailedPreStopHook": true,
	"FailedPostStartHook": true, "BackoffLimitExceeded": true, "DeadlineExceeded": true,
	"UnexpectedAdmissionError": true, "OutOfcpu": true, "OutOfmemory": true,
	// Nodes.
	"OOMKilling": true, "SystemOOM": true, "NodeNotReady": true, "NodeNotSchedulable": true,
	"KubeletNotReady": true, "NetworkNotReady": true, "EvictionThresholdMet": true,
	"FreeDiskSpaceFailed": true, "ImageGCFailed": true, "ContainerGCFailed": true,
	"InvalidDiskCapacity": true, "Rebooted": true, "FailedDraining": true,
	// Volumes.
	"FailedMount": true, "FailedUnMount": true, "FailedAttachVolume": true, "FailedMapVolume": true,
	"FailedBinding": true, "ProvisioningFailed": true, "VolumeResizeFailed": true,
	// Scheduling.
	"FailedScheduling": true,
}

// policyReasons are the reasons an admission or policy controller reports under.
var policyReasons = map[string]bool{
	"PolicyViolation": true, "PolicyApplied": true, "PolicySkipped": true, "PolicyError": true,
}

// policyControllers prefix the reporting component of admission and policy controllers.
var policyControllers = []string{"kyverno", "gatekeeper", "kubewarden", "polaris"}

// eventGroup is the events that share a type, a reason and a kind of object.
type eventGroup struct {
	etype, reason, kind string
	rank                int
	count               int
	objects             map[string]bool
	example             providers.KubeEvent // the newest event of the group
}

// newest is when the group last fired; zero when no event carried a time.
func (g eventGroup) newest() time.Time { return g.example.LastSeen }

func eventRank(e providers.KubeEvent) int {
	switch {
	case e.Type == "Normal":
		return rankNormal
	case policyReasons[e.Reason] || slices.ContainsFunc(policyControllers, func(p string) bool {
		return strings.HasPrefix(e.Source, p)
	}):
		return rankPolicy
	case failureReasons[e.Reason]:
		return rankFailure
	}
	return rankWarning
}

// groupEvents folds events by type, reason and kind of object, failures first and
// the newest group first within a rank.
func groupEvents(events []providers.KubeEvent) []eventGroup {
	type key struct {
		etype, reason, kind string
		rank                int
	}
	at := map[key]int{}
	var groups []eventGroup
	for _, e := range events {
		kind, _, _ := strings.Cut(e.Object, "/")
		k := key{e.Type, e.Reason, kind, eventRank(e)}
		i, ok := at[k]
		if !ok {
			i = len(groups)
			at[k] = i
			groups = append(groups, eventGroup{etype: k.etype, reason: k.reason, kind: k.kind,
				rank: k.rank, objects: map[string]bool{}, example: e})
		}
		g := &groups[i]
		g.count += max(int(e.Count), 1)
		g.objects[e.Object] = true
		if e.LastSeen.After(g.example.LastSeen) {
			g.example = e
		}
	}
	slices.SortStableFunc(groups, func(a, b eventGroup) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), b.newest().Compare(a.newest()))
	})
	return groups
}
