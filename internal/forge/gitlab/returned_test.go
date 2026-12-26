// SPDX-License-Identifier: Apache-2.0

package gitlab

import (
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

func TestBodySaysTheFaultCameBack(t *testing.T) {
	c := New("https://gitlab.example.com", "g/r", "main", nil)
	seen := time.Date(2026, 3, 1, 14, 5, 0, 0, time.FixedZone("CET", 3600))
	for _, tc := range []struct {
		sure bool
		want string
	}{
		{true, "This fault came back."},
		{false, "This fault may have come back."},
	} {
		body := c.mrBody(providers.KBEntry{Title: "T", Returned: &providers.Returned{LastSeen: seen, Sure: tc.sure}})
		for _, want := range []string{tc.want, "2026-03-01 13:05 UTC", "healed by itself"} {
			if !strings.Contains(body, want) {
				t.Errorf("sure=%v: body lacks %q: %s", tc.sure, want, body)
			}
		}
	}
	if strings.Contains(c.mrBody(providers.KBEntry{Title: "T"}), "come back") {
		t.Error("an ordinary entry must not say that it came back")
	}
}
