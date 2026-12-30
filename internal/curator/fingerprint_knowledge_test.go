// SPDX-License-Identifier: Apache-2.0

package curator

import (
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

func TestDupFingerprintUsesKnowledgeKey(t *testing.T) {
	res := providers.Workload{Kind: "Pod", Namespace: "apps", Name: "payments-7d9c8b6f5-abcde"}
	prodA := providers.Investigation{
		Resource:     res,
		TriggerKey:   "kubepodcrashlooping|apps|pod|payments|prod-a",
		KnowledgeKey: "kubepodcrashlooping|apps|pod|payments|production",
	}
	prodB := providers.Investigation{
		Resource:     res,
		TriggerKey:   "kubepodcrashlooping|apps|pod|payments|prod-b",
		KnowledgeKey: "kubepodcrashlooping|apps|pod|payments|production",
	}

	fa, fb := DupFingerprint(prodA), DupFingerprint(prodB)
	if fa == "" || fa != fb {
		t.Fatalf("same incident across clusters sharing KnowledgeKey must produce the same DupFingerprint: %q vs %q", fa, fb)
	}
}

func TestDupFingerprintSeparatesEnvironments(t *testing.T) {
	res := providers.Workload{Kind: "Pod", Namespace: "apps", Name: "payments-7d9c8b6f5-abcde"}
	const tk = "kubepodcrashlooping|apps|pod|payments|shared"
	prod := providers.Investigation{
		Resource:     res,
		TriggerKey:   tk,
		KnowledgeKey: "kubepodcrashlooping|apps|pod|payments|production",
	}
	staging := providers.Investigation{
		Resource:     res,
		TriggerKey:   tk,
		KnowledgeKey: "kubepodcrashlooping|apps|pod|payments|staging",
	}

	fpProd, fpStaging := DupFingerprint(prod), DupFingerprint(staging)
	if fpProd == "" || fpStaging == "" {
		t.Fatalf("expected non-empty fingerprints, got prod=%q staging=%q", fpProd, fpStaging)
	}
	if fpProd == fpStaging {
		t.Fatalf("different KnowledgeKey environments must produce different DupFingerprints: both %q", fpProd)
	}
}

func TestDupFingerprintSingleClusterUnchanged(t *testing.T) {
	res := providers.Workload{Kind: "Pod", Namespace: "apps", Name: "payments-7d9c8b6f5-abcde"}
	const tk = "kubepodcrashlooping|apps|pod|payments|prod-a"

	withoutKnowledgeKey := providers.Investigation{
		Resource:   res,
		TriggerKey: tk,
	}
	withSameKnowledgeKey := providers.Investigation{
		Resource:     res,
		TriggerKey:   tk,
		KnowledgeKey: tk,
	}

	fpEmpty := DupFingerprint(withoutKnowledgeKey)
	fpSame := DupFingerprint(withSameKnowledgeKey)
	if fpEmpty == "" {
		t.Fatal("expected non-empty DupFingerprint when TriggerKey is set")
	}
	if fpEmpty != fpSame {
		t.Fatalf("empty KnowledgeKey must produce the exact same fingerprint as KnowledgeKey == TriggerKey: %q vs %q", fpEmpty, fpSame)
	}
}
