// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

// No message asks the chat to open the links it quotes: they come from alerts, logs and a
// model.
func TestMessagesTurnLinkPreviewsOff(t *testing.T) {
	var posts []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		posts = append(posts, m)
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1.2","event_id":"$abc"}`))
	}))
	defer srv.Close()
	bot := &SlackBot{token: "xoxb-test", channel: "C123", baseURL: srv.URL, http: srv.Client()}
	hook, room := NewSlack(srv.URL), NewMatrix(srv.URL, "!room:hs", "tok")

	ctx, inv := context.Background(), sampleInvestigation()
	missed := providers.Missed{Alerts: []providers.MissedAlert{{Title: "https://a.example", Reason: "r"}}}
	update := providers.KBUpdate{URL: "https://a.example/pull/1"}
	slack := func(m map[string]any) bool { return m["unfurl_links"] == false && m["unfurl_media"] == false }
	matrix := func(m map[string]any) bool {
		for _, field := range []string{"m.url_previews", "com.beeper.linkpreviews"} {
			if l, ok := m[field].([]any); !ok || len(l) != 0 {
				return false
			}
		}
		return true
	}
	for name, tc := range map[string]struct {
		off  func(map[string]any) bool
		send func() error
	}{
		"webhook finding":  {slack, func() error { return hook.Deliver(ctx, inv) }},
		"webhook progress": {slack, func() error { return hook.DeliverProgress(ctx, providers.ProgressUpdate{}) }},
		"webhook line":     {slack, func() error { return hook.DeliverLine(ctx, "https://a.example") }},
		"webhook missed":   {slack, func() error { return hook.DeliverMissed(ctx, missed) }},
		"webhook update":   {slack, func() error { return hook.DeliverKBUpdate(ctx, update) }},
		"bot finding":      {slack, func() error { return bot.Deliver(ctx, inv) }},
		"bot progress":     {slack, func() error { return bot.DeliverProgress(ctx, providers.ProgressUpdate{}) }},
		"bot line":         {slack, func() error { return bot.DeliverLine(ctx, "https://a.example") }},
		"bot missed":       {slack, func() error { return bot.DeliverMissed(ctx, missed) }},
		"bot update":       {slack, func() error { return bot.DeliverKBUpdate(ctx, update) }},
		"bot reply":        {slack, func() error { return bot.ReplyInThread(ctx, "1.2", "", "https://a.example") }},
		"matrix finding":   {matrix, func() error { return room.Deliver(ctx, inv) }},
		"matrix missed":    {matrix, func() error { return room.DeliverMissed(ctx, missed) }},
		"matrix update":    {matrix, func() error { return room.DeliverKBUpdate(ctx, update) }},
		"matrix reply":     {matrix, func() error { return room.ReplyInThread(ctx, "$abc", "", "https://a.example") }},
	} {
		posts = nil
		if err := tc.send(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(posts) == 0 {
			t.Errorf("%s: nothing was sent", name)
		}
		for _, m := range posts {
			if !tc.off(m) {
				t.Errorf("%s: previews are on: %v", name, m)
			}
		}
	}
}
