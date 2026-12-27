// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/coalesce"
	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/providers"
)

// downModel answers every call as a model endpoint returning 503 does.
type downModel struct {
	mu    sync.Mutex
	calls int
}

func (d *downModel) Complete(context.Context, providers.CompletionRequest) (providers.CompletionResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return providers.CompletionResponse{}, providers.Transient(errors.New("model status 503"), 0)
}

func TestModelDownIsReported(t *testing.T) {
	posted := make(chan string, 10)
	slack := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var msg struct{ Text string }
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &msg)
		posted <- msg.Text
	}))
	defer slack.Close()

	model := &downModel{}
	queue := investigate.NewQueue(&investigate.LoopInvestigator{Model: model, Log: discardLog()}, discardLog())
	// The queue's time jumps over each wait, so the minutes between tries cost nothing.
	var mu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	start := now
	queue.SetClock(
		func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		func(d time.Duration) <-chan time.Time {
			mu.Lock()
			defer mu.Unlock()
			now = now.Add(d)
			c := make(chan time.Time, 1)
			c <- now
			return c
		})

	reporter := newMissedReporter(notify.NewMulti(discardLog(), notify.NewSlack(slack.URL)), discardLog())
	group := make(chan time.Time, 1)
	reporter.after = func(time.Duration) <-chan time.Time { return group }
	gaveUp := make(chan struct{})
	hook := onGiveUp(nil, reporter)
	queue.OnGiveUp = func(ctx context.Context, r investigate.Request, why investigate.GiveUp) {
		hook(ctx, r, why)
		close(gaveUp)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { queue.Run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	queue.Enqueue(alert("PodDown", "k"))

	select {
	case <-gaveUp:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("the request was never given up")
	}
	group <- time.Time{}
	select {
	case got := <-posted:
		if want := "⚠️ Not investigated: *PodDown* (apps/web), because the model did not answer after 4 tries."; got != want {
			t.Fatalf("slack got %q, want %q", got, want)
		}
	case <-time.After(400 * time.Millisecond):
		t.Fatal("nothing reached Slack")
	}
	reporter.Drain(context.Background())
	model.mu.Lock()
	defer model.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	if model.calls != 4 || now.Sub(start) != 21*time.Minute || len(posted) != 0 {
		t.Fatalf("tries = %d over %s, further messages = %d; want 4 over 21m and none", model.calls, now.Sub(start), len(posted))
	}
}

// The queue's hook ends the cooldown of the group the request started and reports it.
func TestOnGiveUpReleasesTheGroupAndReports(t *testing.T) {
	var flushed []investigate.Request
	cz := coalesce.New(coalesce.Config{Cooldown: time.Hour}, func(b []investigate.Request) { flushed = append(flushed, b[0]) })
	first := alert("PodDown", "k")
	first.Severity, first.Fingerprint, first.Fingerprints = "critical", "f1", []string{"f1"}
	again := first
	again.Fingerprint = "f2"
	cz.Add(first)
	cz.Add(again)
	if len(flushed) != 1 {
		t.Fatalf("flushed = %d, want the second alert held by the cooldown", len(flushed))
	}

	r := newMissedRig(t)
	onGiveUp(cz, r.m)(context.Background(), first, investigate.GaveUpRefused)
	cz.Add(again)
	if len(flushed) != 2 {
		t.Fatalf("flushed = %d, want the group released", len(flushed))
	}
	r.fire(t)
	if got := r.sink.wait(t); got.Alerts[0].Title != "PodDown" {
		t.Fatalf("message = %+v", got)
	}
}

// Without a model there is no notifier: giving up must neither panic nor send.
func TestOnGiveUpWithoutNotifier(_ *testing.T) {
	var none *notify.Multi
	reporter := newMissedReporter(missedSinkOf(none), discardLog())
	onGiveUp(nil, reporter)(context.Background(), alert("PodDown", "k"), investigate.GaveUpNoSlot)
	reporter.Drain(context.Background())
}
