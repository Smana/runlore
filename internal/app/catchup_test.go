// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/outcome"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/source"
)

type recordedEnqueuer struct {
	mu     sync.Mutex
	titles []string
	reqs   []investigate.Request
}

func (e *recordedEnqueuer) Enqueue(r investigate.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.titles = append(e.titles, r.Title)
	e.reqs = append(e.reqs, r)
}

type lastLooks map[string]time.Time

func (l lastLooks) Recurrence(key string) outcome.TriggerRecurrence {
	return outcome.TriggerRecurrence{Last: l[key]}
}

var catchUpStart = time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

func firingAlert(title, severity string) investigate.Request {
	return investigate.Request{
		Title: title, Severity: severity, Fingerprint: "fp-" + title, TriggerKey: "key-" + title, At: catchUpStart,
	}
}

// catchUpPipeline is the real ingest pipeline: critical alerts only, no debounce hold.
func catchUpPipeline() (*source.Pipeline, *recordedEnqueuer) {
	var noHold config.Duration
	cfg := &config.Config{}
	cfg.Triggers.Incidents.Match.Severity = []string{"critical"}
	cfg.Triggers.Incidents.Dedup.Window = config.Duration(30 * time.Minute)
	cfg.Triggers.Incidents.Debounce = &noHold
	enq := &recordedEnqueuer{}
	return source.NewPipeline(cfg, enq, nil, slog.New(slog.DiscardHandler)), enq
}

func answerWith(reqs ...investigate.Request) func(context.Context) ([]investigate.Request, error) {
	return func(context.Context) ([]investigate.Request, error) { return reqs, nil }
}

func bufferLog() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

func TestCatchUpSkipsAnswered(t *testing.T) {
	pipe, enq := catchUpPipeline()
	log, out := bufferLog()
	stats := lastLooks{
		"key-Answered": catchUpStart.Add(time.Minute),
		"key-Stale":    catchUpStart.Add(-time.Hour),
	}
	catchUp(context.Background(), answerWith(
		firingAlert("Answered", "critical"), firingAlert("Stale", "critical"), firingAlert("Never", "critical"),
	), stats, pipe, time.Millisecond, log)

	if want := []string{"Stale", "Never"}; !slices.Equal(enq.titles, want) {
		t.Errorf("submitted %v, want %v", enq.titles, want)
	}
	for _, want := range []string{"caught up with Alertmanager", "firing=3", "already_answered=1", "submitted=2"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log %q lacks %q", out.String(), want)
		}
	}
}

func TestCatchUpRoutesBeforeRecurrenceCheck(t *testing.T) {
	cl := config.Clusters{
		ClusterLabels: []string{"target_cluster", "cluster"},
		Registry: []config.ClusterEntry{
			{Name: "prod-a", Environment: "prod"},
			{Name: "prod-b", Environment: "prod"},
		},
	}

	type unroutedCall struct {
		req investigate.Request
		why investigate.GiveUp
	}
	var unrouted []unroutedCall

	pipe, enq := catchUpPipeline()
	pipe.WithClusters(cl).WithUnrouted(func(r investigate.Request, why investigate.GiveUp) {
		unrouted = append(unrouted, unroutedCall{req: r, why: why})
	})

	wl := providers.Workload{Namespace: "apps", Kind: "Deployment", Name: "web"}
	centralKey := curator.IncidentKey("HighMem", wl, "central")
	prodAKey := curator.IncidentKey("HighMem", wl, "prod-a")

	mkAlert := func(fp, target string) investigate.Request {
		return investigate.Request{
			Source:      investigate.SourceAlert,
			Title:       "HighMem",
			Severity:    "critical",
			Workload:    wl,
			Fingerprint: fp,
			TriggerKey:  centralKey,
			At:          catchUpStart,
			Labels: map[string]string{
				"cluster":        "central",
				"target_cluster": target,
			},
		}
	}

	// prod-a is already answered under its routed TriggerKey; central and "" are
	// also present to verify neither falsely suppresses prod-b or unroutable alerts.
	stats := lastLooks{
		prodAKey:   catchUpStart.Add(time.Minute),
		centralKey: catchUpStart.Add(time.Minute),
		"":         catchUpStart.Add(time.Minute),
	}

	log, out := bufferLog()
	catchUp(context.Background(), answerWith(
		mkAlert("fp-prod-a", "prod-a"),
		mkAlert("fp-prod-b", "prod-b"),
		mkAlert("fp-unconfigured", "staging-unconfigured"),
	), stats, pipe, time.Millisecond, log)

	if len(enq.reqs) != 1 {
		t.Fatalf("enqueued %d requests (%+v), want 1 (prod-b)", len(enq.reqs), enq.reqs)
	}
	if enq.reqs[0].Cluster != "prod-b" || enq.reqs[0].Fingerprint != "fp-prod-b" {
		t.Errorf("enqueued Cluster=%q Fingerprint=%q, want prod-b / fp-prod-b",
			enq.reqs[0].Cluster, enq.reqs[0].Fingerprint)
	}

	if len(unrouted) != 1 {
		t.Fatalf("unrouted %d alerts (%+v), want 1 (staging-unconfigured)", len(unrouted), unrouted)
	}
	if unrouted[0].req.Fingerprint != "fp-unconfigured" || unrouted[0].why != investigate.GaveUpClusterNotConfigured {
		t.Errorf("unrouted Fingerprint=%q why=%q, want fp-unconfigured / %q",
			unrouted[0].req.Fingerprint, unrouted[0].why, investigate.GaveUpClusterNotConfigured)
	}

	for _, want := range []string{"caught up with Alertmanager", "firing=3", "already_answered=1", "submitted=2"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log %q lacks %q", out.String(), want)
		}
	}
}

func TestCatchUpWithoutTriggerKey(t *testing.T) {
	pipe, enq := catchUpPipeline()
	req := firingAlert("Keyless", "critical")
	req.TriggerKey = ""
	// A look recorded under the empty key must not answer it.
	catchUp(context.Background(), answerWith(req), lastLooks{"": catchUpStart.Add(time.Hour)}, pipe,
		time.Millisecond, slog.New(slog.DiscardHandler))
	if len(enq.titles) != 1 {
		t.Errorf("submitted %v, want the alert", enq.titles)
	}
}

func TestCatchUpWithDisabledLedger(t *testing.T) {
	pipe, enq := catchUpPipeline()
	var ledger *outcome.Ledger // typed nil
	catchUp(context.Background(), answerWith(firingAlert("A", "critical")), ledger, pipe,
		time.Millisecond, slog.New(slog.DiscardHandler))
	if len(enq.titles) != 1 {
		t.Errorf("submitted %v, want the alert", enq.titles)
	}
}

func TestCatchUpRetries(t *testing.T) {
	pipe, enq := catchUpPipeline()
	calls := 0
	firing := func(context.Context) ([]investigate.Request, error) {
		if calls++; calls < 3 {
			return nil, errors.New("not yet")
		}
		return []investigate.Request{firingAlert("A", "critical")}, nil
	}
	catchUp(context.Background(), firing, lastLooks{}, pipe, time.Millisecond, slog.New(slog.DiscardHandler))
	if calls != 3 || len(enq.titles) != 1 {
		t.Errorf("calls = %d, submitted %v; want 3 calls and one submission", calls, enq.titles)
	}
}

func TestCatchUpGivesUp(t *testing.T) {
	pipe, enq := catchUpPipeline()
	log, out := bufferLog()
	calls := 0
	firing := func(context.Context) ([]investigate.Request, error) {
		calls++
		return nil, errors.New("down")
	}
	catchUp(context.Background(), firing, lastLooks{}, pipe, time.Millisecond, log)
	if calls != 5 || len(enq.titles) != 0 {
		t.Errorf("calls = %d, submitted %v; want 5 calls and nothing", calls, enq.titles)
	}
	if got := strings.Count(out.String(), "level=WARN"); got != 1 {
		t.Errorf("want one warning, got %d: %s", got, out.String())
	}
}

func TestCatchUpStopsWithLeadership(t *testing.T) {
	pipe, enq := catchUpPipeline()
	log, out := bufferLog()
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		catchUp(ctx, func(context.Context) ([]investigate.Request, error) {
			calls++
			cancel()
			return nil, errors.New("down")
		}, lastLooks{}, pipe, time.Hour, log)
	}()
	select {
	case <-done:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("catchUp outlived its leadership")
	}
	if calls != 1 || len(enq.titles) != 0 || strings.Contains(out.String(), "level=WARN") {
		t.Errorf("calls = %d, submitted %v, log %q", calls, enq.titles, out.String())
	}
}

func TestCatchUpDropsAnAnswerAfterLeadershipIsLost(t *testing.T) {
	pipe, enq := catchUpPipeline()
	ctx, cancel := context.WithCancel(context.Background())
	catchUp(ctx, func(context.Context) ([]investigate.Request, error) {
		cancel()
		return []investigate.Request{firingAlert("A", "critical")}, nil
	}, lastLooks{}, pipe, time.Millisecond, slog.New(slog.DiscardHandler))
	if len(enq.titles) != 0 {
		t.Errorf("a replica that no longer leads submitted %v", enq.titles)
	}
}

func TestCatchUpHonoursThePolicy(t *testing.T) {
	pipe, enq := catchUpPipeline()
	catchUp(context.Background(), answerWith(firingAlert("Minor", "warning"), firingAlert("Major", "critical")),
		lastLooks{}, pipe, time.Millisecond, slog.New(slog.DiscardHandler))
	if want := []string{"Major"}; !slices.Equal(enq.titles, want) {
		t.Errorf("submitted %v, want %v", enq.titles, want)
	}
}

func TestCatchUpAndWebhookSubmitOnce(t *testing.T) {
	for range 50 {
		pipe, enq := catchUpPipeline()
		req := firingAlert("A", "critical")
		var wg sync.WaitGroup
		wg.Go(func() {
			catchUp(context.Background(), answerWith(req), lastLooks{}, pipe, time.Millisecond, slog.New(slog.DiscardHandler))
		})
		wg.Go(func() {
			pipe.Ingest(context.Background(), source.MatchGated, source.DecodeResult{Requests: []investigate.Request{req}})
		})
		wg.Wait()
		if len(enq.titles) != 1 {
			t.Fatalf("submitted %v, want once", enq.titles)
		}
	}
}

func loadCatchUpConfig(t *testing.T, yml string) (*config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runlore.yaml")
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Load(path)
}

func TestURLFallsBackToFactory(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+"?receiver="+r.URL.Query().Get("receiver"))
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	for _, tc := range []struct{ name, yml, want string }{
		{"own url", "sources:\n  alertmanager:\n    url: " + srv.URL + "/own\n    receiver: runlore\n" +
			"factory:\n  verify:\n    alertmanager_url: " + srv.URL + "/factory\n", "/own/api/v2/alerts?receiver=^runlore$"},
		{"factory url", "sources:\n  alertmanager: {}\nfactory:\n  verify:\n    alertmanager_url: " + srv.URL + "/factory\n",
			"/factory/api/v2/alerts?receiver="},
	} {
		cfg, err := loadCatchUpConfig(t, tc.yml)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		firing := buildFiring(cfg, slog.New(slog.DiscardHandler))
		if firing == nil {
			t.Fatalf("%s: nothing to ask", tc.name)
		}
		asked = nil
		if _, err := firing(context.Background()); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !slices.Equal(asked, []string{tc.want}) {
			t.Errorf("%s: asked %v, want %s", tc.name, asked, tc.want)
		}
	}
}

func TestURLAbsent(t *testing.T) {
	for name, tc := range map[string]struct {
		yml   string
		lines int
	}{
		"source on, no url": {"sources:\n  alertmanager: {}\n", 1},
		"source off":        {"factory:\n  verify:\n    alertmanager_url: http://am:9093\n", 0},
	} {
		cfg, err := loadCatchUpConfig(t, tc.yml)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		log, out := bufferLog()
		if buildFiring(cfg, log) != nil {
			t.Errorf("%s: want nothing to ask", name)
		}
		if got := strings.Count(out.String(), "\n"); got != tc.lines {
			t.Errorf("%s: %d log lines, want %d: %s", name, got, tc.lines, out.String())
		}
	}
}

func TestURLValidation(t *testing.T) {
	for _, tc := range []struct{ block, wantErr string }{
		{"{}", ""},
		{"", ""},
		{"{enabled: true}", ""}, // ignored, as it always was
		{"{url: 'http://am:9093', receiver: runlore}", ""},
		{"{url: 'https://bob:s3cret@am.example'}", ""},
		{"{url: 'ftp://x'}", "sources.alertmanager.url"},
		{"{url: 'am:9093'}", "sources.alertmanager.url"},
		{"{url: 'http://'}", "sources.alertmanager.url"},
		{"{url: 'http://bob:s3cret@%zz'}", "sources.alertmanager.url"},
		{"{receivers: runlore}", `unknown key "receivers"`},
		{"{url: [a]}", "sources.alertmanager"},
	} {
		_, err := loadCatchUpConfig(t, "sources:\n  alertmanager: "+tc.block+"\n")
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%q: %v", tc.block, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%q: err = %v, want %q", tc.block, err, tc.wantErr)
		case err != nil && strings.Contains(err.Error(), "s3cret"):
			t.Errorf("%q: the error carries the password: %v", tc.block, err)
		}
	}
}
