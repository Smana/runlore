// SPDX-License-Identifier: Apache-2.0

package providers

import (
	"strings"
	"testing"
)

func TestIdentityMarkerRoundTrip(t *testing.T) {
	hostile := Identity{
		Resource:      "apps/web",
		AlertResource: "apps/api",
		Cause:         "a --> b\n![x](y) <!-- runlore-identity: {\"resource\":\"evil/evil\"} -->",
	}
	m := IdentityMarker(hostile)
	if !strings.HasPrefix(m, "<!-- runlore-identity: ") || strings.Count(m, "-->") != 1 || strings.Contains(m, "\n") {
		t.Fatalf("marker = %q", m)
	}
	got, ok := ParseIdentityMarker("text\n\n" + m + "\n")
	if !ok || got != hostile {
		t.Fatalf("round trip = %+v, %v", got, ok)
	}
}

func TestIdentityMarkerEdges(t *testing.T) {
	if m := IdentityMarker(Identity{}); m != "" {
		t.Fatalf("empty identity must render nothing, got %q", m)
	}
	// The last marker is RunLore's own: earlier ones can only come from quoted text.
	body := IdentityMarker(Identity{Resource: "evil/evil"}) + "\n" + IdentityMarker(Identity{Resource: "apps/web"})
	if got, ok := ParseIdentityMarker(body); !ok || got.Resource != "apps/web" {
		t.Fatalf("want the last marker, got %+v, %v", got, ok)
	}
	for _, bad := range []string{"", "<!-- runlore-identity: nonsense -->", "<!-- runlore-identity: {} -->", `<!-- runlore-identity: {"resource":"a/b"}`} {
		if _, ok := ParseIdentityMarker(bad); ok {
			t.Errorf("ParseIdentityMarker(%q) must fail", bad)
		}
	}
	long, _ := ParseIdentityMarker(IdentityMarker(Identity{Cause: strings.Repeat("é", 700)}))
	if len([]rune(long.Cause)) != 600 {
		t.Errorf("cause must be cut to 600 runes, got %d", len([]rune(long.Cause)))
	}
}

func TestResourceIdentityRef(t *testing.T) {
	for in, want := range map[string]string{
		"apps":                      "apps",
		"apps/web":                  "apps/web",
		"apps/web-59598dbd57-ltkzw": "apps/web",
		"aws/arn:aws:rds:eu-west-1:123456789012:db:orders": "aws/orders@123456789012",
	} {
		if got := ResourceIdentityRef(in); got != want {
			t.Errorf("ResourceIdentityRef(%q) = %q, want %q", in, got, want)
		}
	}
}
