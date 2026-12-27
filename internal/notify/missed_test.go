// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

// missedSlack sends m through the Slack webhook and returns the message text.
func missedSlack(t *testing.T, m providers.Missed) string {
	t.Helper()
	f := newFakeSlack(t)
	if err := f.webhook().DeliverMissed(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	text, _ := f.accepted[0]["text"].(string)
	return text
}

// missedMatrix sends m through Matrix and returns the event's body and formatted_body.
func missedMatrix(t *testing.T, m providers.Missed) (string, string) {
	t.Helper()
	f := newFakeSlack(t) // any server that records the JSON it was sent
	mx := NewMatrix(f.srv.URL, "!r:hs", "tok")
	mx.http = f.srv.Client()
	if err := mx.DeliverMissed(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	body, _ := f.accepted[0]["body"].(string)
	formatted, _ := f.accepted[0]["formatted_body"].(string)
	return body, formatted
}

func TestMissedReadsAsOneSentence(t *testing.T) {
	m := providers.Missed{Alerts: []providers.MissedAlert{
		{Title: "PodDown", Resource: "apps/web", Reason: "the model did not answer after 4 tries"},
	}}
	want := "⚠️ Not investigated: *PodDown* (apps/web), because the model did not answer after 4 tries."
	if got := missedSlack(t, m); got != want {
		t.Fatalf("slack = %q, want %q", got, want)
	}
	body, formatted := missedMatrix(t, m)
	if want := strings.ReplaceAll(want, "*", ""); body != want {
		t.Fatalf("matrix body = %q, want %q", body, want)
	}
	if !strings.Contains(formatted, "<strong>PodDown</strong> (apps/web)") {
		t.Fatalf("matrix formatted_body = %q", formatted)
	}
}

func TestMissedIsEscaped(t *testing.T) {
	m := providers.Missed{Alerts: []providers.MissedAlert{
		{Title: "<!channel> *x* <b> @room", Resource: "<!here>\nforged line", Reason: "no free slot for an hour"},
		{Title: "token leak password=hunter2hunter2", Reason: "no free slot for an hour"},
	}}
	slack := missedSlack(t, m)
	if strings.Contains(slack, "<!") || !strings.Contains(slack, "&lt;!channel&gt;") {
		t.Fatalf("slack can be pinged: %q", slack)
	}
	body, formatted := missedMatrix(t, m)
	if strings.Contains(formatted, "<b>") || !strings.Contains(formatted, "&lt;b&gt;") {
		t.Fatalf("matrix markup not escaped: %q", formatted)
	}
	if strings.Contains(body, "@room") {
		t.Fatalf("matrix body pings the room: %q", body)
	}
	for _, out := range []string{slack, body, formatted} {
		if strings.Contains(out, "hunter2hunter2") {
			t.Fatalf("secret left the process: %q", out)
		}
		if strings.Contains(out, "\nforged line") {
			t.Fatalf("alert text started a line of its own: %q", out)
		}
	}
}

func TestMissedGroupsRest(t *testing.T) {
	m := providers.Missed{More: 7}
	for _, name := range []string{"A1", "A2", "A3", "A4", "A5"} {
		m.Alerts = append(m.Alerts, providers.MissedAlert{Title: name, Reason: "no free slot for an hour"})
	}
	slack := missedSlack(t, m)
	body, formatted := missedMatrix(t, m)
	for _, out := range []string{slack, body, formatted} {
		if !strings.Contains(out, "and 7 more") || !strings.Contains(out, "A5") {
			t.Fatalf("want the five names and \"and 7 more\": %q", out)
		}
	}
	m.Alerts = append(m.Alerts, providers.MissedAlert{Title: "A6"})
	if got := missedSlack(t, m); strings.Contains(got, "A6") || !strings.Contains(got, "and 8 more") {
		t.Fatalf("a sixth alert is counted, not named: %q", got)
	}
}

func TestMissedIsRetried(t *testing.T) {
	f := newFakeSlack(t, tooMany)
	silent := &downSink{} // no DeliverMissed: skipped
	r := newRetryRig(t, f.bot(), silent)
	m := providers.Missed{Alerts: []providers.MissedAlert{{Title: "PodDown", Reason: "no free slot for an hour"}}}
	if err := r.m.DeliverMissed(context.Background(), m); err == nil {
		t.Fatal("want the first error")
	}
	r.clock.elapse(r.clock.next(t))
	r.settle(t)
	f.want(t, 2, 1)
	if len(silent.calls) != 0 {
		t.Fatalf("a sink without the capability was called: %v", silent.calls)
	}
}
