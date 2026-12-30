// SPDX-License-Identifier: Apache-2.0

package factory

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestNotifierPersistsClusterAndEnvironmentOnRecord(t *testing.T) {
	t.Run("round_trips_cluster_and_environment", func(t *testing.T) {
		n, _, l, _ := newTestNotifier(t, []int{201})
		inv := testInvestigation()
		inv.Cluster = "prod-eu"
		inv.Environment = "production"

		if err := n.Deliver(context.Background(), inv); err != nil {
			t.Fatalf("Deliver: %v", err)
		}

		if err := l.Reload(); err != nil {
			t.Fatalf("Reload: %v", err)
		}

		got, ok := l.Get(inv.TriggerKey)
		if !ok {
			t.Fatalf("record %q not found after Reload", inv.TriggerKey)
		}
		if got.Cluster != "prod-eu" {
			t.Fatalf("Cluster = %q, want %q", got.Cluster, "prod-eu")
		}
		if got.Environment != "production" {
			t.Fatalf("Environment = %q, want %q", got.Environment, "production")
		}
	})

	t.Run("omits_empty_cluster_and_environment_in_json", func(t *testing.T) {
		n, _, l, _ := newTestNotifier(t, []int{201})
		inv := testInvestigation()
		inv.Cluster = ""
		inv.Environment = ""

		if err := n.Deliver(context.Background(), inv); err != nil {
			t.Fatalf("Deliver: %v", err)
		}

		raw, err := os.ReadFile(l.path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		text := string(raw)
		if strings.Contains(text, `"cluster"`) {
			t.Fatalf("expected empty cluster to be omitted from ledger JSON, got %s", text)
		}
		if strings.Contains(text, `"environment"`) {
			t.Fatalf("expected empty environment to be omitted from ledger JSON, got %s", text)
		}

		b, err := json.Marshal(Record{TriggerKey: "k1"})
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if strings.Contains(string(b), `"cluster"`) || strings.Contains(string(b), `"environment"`) {
			t.Fatalf("expected omitempty on Record JSON, got %s", string(b))
		}
	})
}
