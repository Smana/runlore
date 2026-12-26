// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
	"time"
)

func TestRecurrenceCooldownMax(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cooldown, max time.Duration
		want          time.Duration
		wantErr       bool
	}{
		{name: "default", want: 12 * time.Hour},
		{name: "default with a cooldown", cooldown: 30 * time.Minute, want: 12 * time.Hour},
		{name: "default raised to a larger cooldown", cooldown: 20 * time.Hour, want: 20 * time.Hour},
		{name: "explicit", cooldown: 30 * time.Minute, max: 2 * time.Hour, want: 2 * time.Hour},
		{name: "explicit equal to the cooldown", cooldown: time.Hour, max: time.Hour, want: time.Hour},
		{name: "explicit below the cooldown", cooldown: time.Hour, max: time.Minute, want: time.Minute, wantErr: true},
		{name: "negative", max: -time.Hour, want: -time.Hour, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Config{}
			c.Investigation.RecurrenceCooldown = Duration(tc.cooldown)
			c.Investigation.RecurrenceCooldownMax = Duration(tc.max)
			c.Outcome.LedgerPath = "/tmp/outcomes.jsonl"
			ApplyDefaults(c)
			if got := c.Investigation.RecurrenceCooldownMax.Std(); got != tc.want {
				t.Fatalf("max = %s, want %s", got, tc.want)
			}
			err := c.Validate()
			rejected := err != nil && strings.Contains(err.Error(), "recurrence_cooldown_max")
			if rejected != tc.wantErr {
				t.Fatalf("Validate = %v, want a recurrence_cooldown_max error: %v", err, tc.wantErr)
			}
		})
	}
}
