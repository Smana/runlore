// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"strings"

	"github.com/Smana/runlore/internal/config"
)

// Unrouted classifies why an alert could not be routed to a configured cluster.
type Unrouted string

const (
	// UnroutedNone indicates the alert matched a registered cluster entry.
	UnroutedNone Unrouted = ""
	// UnroutedNoLabel indicates none of the configured cluster label keys were present with a non-empty value.
	UnroutedNoLabel Unrouted = "no_label"
	// UnroutedNotConfigured indicates the resolved cluster label value does not match any registered cluster entry.
	UnroutedNotConfigured Unrouted = "not_configured"
)

// FirstLabelValue returns the trimmed value of the first key in keys present in
// labels with a non-empty value, or "" if none match.
func FirstLabelValue(labels map[string]string, keys []string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(labels[k]); v != "" {
			return v
		}
	}
	return ""
}

// Resolve maps alert labels to a configured cluster entry using c.Labels() and
// exact name matching against c.Registry. Empty or whitespace-only label values
// count as absent.
func Resolve(c config.Clusters, labels map[string]string) (entry config.ClusterEntry, value string, why Unrouted) {
	value = FirstLabelValue(labels, c.Labels())
	if value == "" {
		return config.ClusterEntry{}, "", UnroutedNoLabel
	}
	entry, ok := c.Entry(value)
	if !ok {
		return config.ClusterEntry{}, value, UnroutedNotConfigured
	}
	return entry, value, UnroutedNone
}
