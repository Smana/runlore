// SPDX-License-Identifier: Apache-2.0

package providers

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestTransientMark(t *testing.T) {
	base := errors.New("boom")
	cases := []struct {
		name  string
		err   error
		after time.Duration
		ok    bool
	}{
		{"nil", nil, 0, false},
		{"nil stays nil", Transient(nil, time.Second), 0, false},
		{"unmarked", base, 0, false},
		{"marked", Transient(base, 0), 0, true},
		{"wrapped, with a wait", fmt.Errorf("send: %w", Transient(base, time.Minute)), time.Minute, true},
		{"inside a join", errors.Join(base, Transient(base, time.Second)), time.Second, true},
		{"flattened by %v", fmt.Errorf("send: %v", Transient(base, 0)), 0, false}, //nolint:errorlint // the point of the case
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			after, ok := IsTransient(tc.err)
			if after != tc.after || ok != tc.ok {
				t.Fatalf("IsTransient = %v, %v; want %v, %v", after, ok, tc.after, tc.ok)
			}
		})
	}
	if err := Transient(base, 0); !errors.Is(err, base) || err.Error() != "boom" {
		t.Fatalf("the mark must keep the error: %v", err)
	}
}
