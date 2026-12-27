// SPDX-License-Identifier: Apache-2.0

package providers_test

import (
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestSuggestionRisk(t *testing.T) {
	const (
		none = providers.RiskUnknown
		rev  = providers.RiskReversible
		loss = providers.RiskDataLoss
	)
	tests := []struct {
		op, text string
		want     providers.Risk
	}{
		// the plan's rows
		{"", "delete the old WAL files", loss},
		{"", "Force a rollout", loss},
		{"", "run `kubectl delete pvc x`", loss},
		{"", "DROP TABLE sessions;", loss},
		{"", "wipe the volume", loss},
		{"suspend", "suspend the HelmRelease", rev},
		{"revert_pr", "revert the chart bump", rev},
		{"suspend", "suspend it, then delete the PVC", loss},
		{"", "increase the memory limit", none},
		{"", "do not delete the PVC", none},
		{"", "the deleted pod was recreated", none},
		{"", "enforce the policy", none},

		// common forms
		{"", "it deletes the backups", loss},
		{"", "start by deleting the backup files", loss},
		{"", "approve the deletion of the backup files", loss},
		{"", "the old files can be safely deleted", loss},
		{"", "get the volume wiped", none}, // known miss: a participle after its object

		// everyday verbs, which lose data only when what follows holds some
		{"", "Remove the old backup files", loss},
		{"", "remove stale base backups from the bucket", loss},
		{"", "clear the data directory", loss},
		{"", "empty the bucket", loss},
		{"", "erase the disk", loss},
		{"", "clean up old WAL segments", loss},
		{"", "overwrite the database with the last dump", loss},
		{"", "reset the PVC", loss},
		{"", "recreate the PersistentVolumeClaim", loss},
		{"", "the volume can be removed", loss},
		{"", "remove the memory limit", none},
		{"", "remove the taint from the node", none},
		{"", "remove the annotation from the database", none},
		{"", "clear the alert", none},
		{"", "recreate the pod", none},
		{"", "do not remove the volume", none},
		{"", "the removed volume was empty", none},
		{"", "drop the index", loss},
		{"", "dropping the replication slot frees the disk", loss},
		{"", "drop the requests table", loss},
		{"", "purge the queue", loss},
		{"", "truncating the log table", loss},
		{"", "prune unused images", loss},
		{"", "set spec.prune to true", loss},
		{"", "format the data disk", loss},
		{"", "reformat the volume", loss},
		{"", "forcing the upgrade", loss},
		{"", "retry with --force", loss},
		{"", "force-delete the stuck pod", loss},
		{"", "destroy the stack", loss},

		// commands
		{"", "rm -rf /var/lib/postgresql/data/pg_wal", loss},
		{"", "run mkfs.ext4 /dev/nvme1n1", loss},
		{"", "dd if=/dev/zero of=/dev/sda", loss},
		{"", "git reset --hard origin/main", loss},
		{"", "git push -f origin main", loss},
		{"", "helm uninstall harbor", loss},
		{"", "etcdctl del /registry --prefix", loss},
		{"", "redis-cli FLUSHALL", loss},
		{"", "aws ec2 terminate-instances --instance-ids i-1", loss},
		{"", "aws s3 rb s3://backups", loss},
		{"", "kubectl run debug --rm -it --image=busybox", none},

		// negations
		{"", "Never delete the PVC", none},
		{"", "don’t manually delete the lock file", none},
		{"", "restart it without deleting the volume", none},
		{"", "scale down instead of deleting the StatefulSet", none},
		{"", "the data must not be deleted", none},
		{"", "do not delete the PVC, delete the pod", loss},
		{"", "if you don't, delete the PVC", loss},

		// descriptions, not instructions
		{"", "check the dropped packets", none},
		{"", "the NetworkPolicy drops traffic from the gateway", none},
		{"", "investigate the drop in throughput", none},
		{"", "use it as a drop-in replacement", none},
		{"", "gather more information", none},
		{"", "force-reconcile the parent SQLInstance", none},
		{"", "force a sync of the ExternalSecret", none},
		{"", "force a reconciliation, then delete the PVC", loss},
		{"", "wait until the rate drops below 10M tokens", none},
		{"", "DeleteSecret marks the secret for deletion with a recovery window", none},
		{"", "schedule the volume for deletion", loss},
		{"", "force the node to drain", loss},
		{"", "switch the log format to JSON", none},
		{"", "run kubectl get pod --format json", none},
		{"", "enable deletion protection on the database", none},
		{"", "raise the workforce limit", none},

		{"nope", "scale the deployment", none},
		{"", "", none},
	}
	for _, tt := range tests {
		if got := providers.SuggestionRisk(tt.op, tt.text); got != tt.want {
			t.Errorf("SuggestionRisk(%q, %q) = %v, want %v", tt.op, tt.text, got, tt.want)
		}
	}
}

func TestRiskLabel(t *testing.T) {
	for r, want := range map[providers.Risk]string{
		providers.RiskUnknown:    "",
		providers.RiskReversible: " (reversible)",
		providers.RiskDataLoss:   " ⚠️ may lose data, check first",
	} {
		if got := r.Label(); got != want {
			t.Errorf("Risk(%d).Label() = %q, want %q", r, got, want)
		}
	}
}
