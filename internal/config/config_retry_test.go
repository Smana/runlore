// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNotifyRetryFor(t *testing.T) {
	cases := []struct {
		name, yaml string
		want       time.Duration
		bad        bool
	}{
		{name: "unset is an hour", yaml: "notify: {}\n", want: time.Hour},
		{name: "explicit zero is one attempt", yaml: "notify: {retry_for: 0}\n", want: 0},
		{name: "set", yaml: "notify: {retry_for: 10m}\n", want: 10 * time.Minute},
		{name: "negative", yaml: "notify: {retry_for: -1m}\n", bad: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runlore.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path)
			if tc.bad {
				if err == nil {
					t.Fatal("want an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := c.Notify.RetryFor; got == nil || got.Std() != tc.want {
				t.Fatalf("retry_for = %v, want %v", got, tc.want)
			}
		})
	}
}
