// SPDX-License-Identifier: Apache-2.0

package action

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Smana/runlore/internal/audit"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/telemetry"
)

// funcExecutor runs a func as an action.
type funcExecutor func() error

func (f funcExecutor) Execute(context.Context, providers.Action) error { return f() }

var suspendWeb = providers.Action{Op: "suspend", Target: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "web"}}

func openLog(t *testing.T) (*audit.Logger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := audit.OpenVerified(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, path
}

func TestAttemptIsRecordedFirst(t *testing.T) {
	l, path := openLog(t)
	var during []byte
	exec := NewAuditedExecutor(funcExecutor(func() error {
		during, _ = os.ReadFile(path) //nolint:gosec // test path
		return nil
	}), l)
	if err := exec.Execute(ContextWithActor(context.Background(), "approve:slack:U1"), suspendWeb); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"decision":"attempting"`, `"actor":"approve:slack:U1"`, `"target":"Kustomization/apps/web"`} {
		if !strings.Contains(string(during), want) {
			t.Errorf("while the action ran the log lacked %s:\n%s", want, during)
		}
	}
	if got, err := audit.VerifyFile(path); err != nil || got.Records != 2 || len(got.Unanswered) != 0 {
		t.Fatalf("after: %+v, %v", got, err)
	}
}

func TestUnwritableLogRefusesAction(t *testing.T) {
	l, _ := openLog(t)
	_ = l.Close()
	reader := sdkmetric.NewManualReader()
	counter, err := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t").Int64Counter("failures")
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	ran := false
	exec := NewAuditedExecutor(funcExecutor(func() error { ran = true; return nil }), l,
		WithExecutorLogger(slog.New(slog.NewTextHandler(&logged, nil))),
		WithExecutorMetrics(&telemetry.Metrics{AuditWriteFailures: counter}))

	err = exec.Execute(context.Background(), suspendWeb)
	if !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("err = %v, want ErrNotRecorded", err)
	}
	if ran {
		t.Fatal("an action that cannot be recorded ran")
	}
	if !strings.Contains(logged.String(), "level=ERROR") {
		t.Errorf("no error log line: %q", logged.String())
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	if len(rm.ScopeMetrics) != 1 || rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Sum[int64]).DataPoints[0].Value != 1 {
		t.Errorf("failure counter = %+v, want 1", rm.ScopeMetrics)
	}
}

func TestLostResultIsLoggedNotFailed(t *testing.T) {
	l, _ := openLog(t)
	var logged bytes.Buffer
	exec := NewAuditedExecutor(funcExecutor(func() error { return l.Close() }), l,
		WithExecutorLogger(slog.New(slog.NewTextHandler(&logged, nil))))
	if err := exec.Execute(context.Background(), suspendWeb); err != nil {
		t.Fatalf("the action ran, so it did not fail: %v", err)
	}
	if !strings.Contains(logged.String(), "level=ERROR") {
		t.Errorf("a result that was not recorded must be logged: %q", logged.String())
	}
}
