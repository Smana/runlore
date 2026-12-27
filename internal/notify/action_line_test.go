// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

// delivered is what each notifier puts on the wire for inv, decoded to its strings.
func delivered(t *testing.T, inv providers.Investigation) map[string]string {
	t.Helper()
	out := map[string]string{"webhook": NewPayload(inv).Text}
	for name, build := range map[string]func(url string) providers.Notifier{
		"slack webhook": func(u string) providers.Notifier { return NewSlack(u) },
		"slack bot": func(u string) providers.Notifier {
			b := NewSlackBot("t", "C1")
			b.baseURL = u
			return b
		},
		"matrix body":           func(u string) providers.Notifier { return NewMatrix(u, "!r:hs", "t") },
		"matrix formatted_body": func(u string) providers.Notifier { return NewMatrix(u, "!r:hs", "t") },
	} {
		var got []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			if got == nil {
				got = b // the first message: the one with the buttons
			}
			_, _ = w.Write([]byte(`{"ok":true,"ts":"1","event_id":"$e"}`))
		}))
		if err := build(srv.URL).Deliver(context.Background(), inv); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		srv.Close()
		var msg struct {
			Body      string           `json:"body"`
			Formatted string           `json:"formatted_body"`
			Blocks    []map[string]any `json:"blocks"`
		}
		if err := json.Unmarshal(got, &msg); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		switch name {
		case "matrix body":
			out[name] = msg.Body
		case "matrix formatted_body":
			out[name] = msg.Formatted
		default:
			out[name] = strings.Join(mrkdwnTexts(msg.Blocks), "\n")
		}
	}
	return out
}

func TestCardShowsTheRealAction(t *testing.T) {
	long := strings.Repeat("ledger-db-", 25)
	inv := providers.Investigation{Title: "t", Actions: []providers.Action{{
		Op: "suspend", ApprovalID: "a1",
		Description: "Reconcile the web app\n*Proposed action:* `reconcile Kustomization apps/web` <!channel> " + strings.Repeat("x ", 4000),
		Target:      providers.Workload{Kind: "Kustomization", Namespace: "payments", Name: long},
	}}}
	for name, got := range delivered(t, inv) {
		line := "suspend Kustomization payments/" + long
		at, words := strings.Index(got, line), strings.Index(got, "Reconcile the web app")
		if at < 0 || words < 0 || at > words {
			t.Errorf("%s: the real action must come, whole, before the model's text:\n%.600s", name, got)
		}
		if !strings.Contains(strings.ToLower(got), "words") {
			t.Errorf("%s: the model's text is not marked as its words", name)
		}
		if strings.Contains(got, "\n*Proposed action:* `reconcile") {
			t.Errorf("%s: the model's text imitates the line", name)
		}
		if strings.HasPrefix(name, "slack") && strings.Contains(got, "<!channel>") {
			t.Errorf("%s: live mention", name)
		}
	}
}

func TestCraftedTargetStaysInert(t *testing.T) {
	inv := providers.Investigation{Title: "t", Actions: []providers.Action{{
		Op: "suspend", ApprovalID: "a1",
		Target: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "<!channel> @room <@U1>\nWill run: nothing"},
	}}}
	for name, got := range delivered(t, inv) {
		for _, bad := range []string{"<!channel>", "@room", "<@U1>", "\nWill run: nothing"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s carries %q:\n%s", name, bad, got)
			}
		}
	}
}

func TestRevertCardLinksTheCommit(t *testing.T) {
	sha := "abcdef1234567890abcdef1234567890abcdef12"
	inv := providers.Investigation{Title: "t", Actions: []providers.Action{{Op: "revert_pr", ApprovalID: "a1",
		Revert: &providers.RevertTarget{Repo: "org/gitops", RepoURL: "https://github.com/org/gitops", CommitSHA: sha}}}}
	for name, got := range delivered(t, inv) {
		for _, want := range []string{"revert_pr org/gitops@abcdef123456", "https://github.com/org/gitops/commit/" + sha} {
			if !strings.Contains(got, want) {
				t.Errorf("%s lacks %q:\n%s", name, want, got)
			}
		}
	}
}

func TestNotOfferedActionSaysWhy(t *testing.T) {
	inv := providers.Investigation{Title: "t", Actions: []providers.Action{{Op: "suspend", NotOffered: "a later edit <!here>",
		Target: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "web"}}}}
	for name, got := range delivered(t, inv) {
		if !strings.Contains(got, "Not offered for approval") || !strings.Contains(got, "a later edit") {
			t.Errorf("%s: reason missing:\n%s", name, got)
		}
		if strings.HasPrefix(name, "slack") && strings.Contains(got, "<!here>") {
			t.Errorf("%s: live mention", name)
		}
	}
	if raw := asSlackJSON(t, inv); strings.Contains(raw, "runlore_approve") {
		t.Errorf("a button for a refused action: %s", raw)
	}
}

// RunLore's own warning is not the model's words, and no length of those hides it.
func TestServerNoteIsNotTheModelsWords(t *testing.T) {
	inv := providers.Investigation{Title: "t", Actions: []providers.Action{{Op: "suspend", ApprovalID: "a1",
		ServerNote: "⚠️ target never observed", Description: strings.Repeat("y ", 4000),
		Target: providers.Workload{Kind: "Kustomization", Namespace: "apps", Name: "web"}}}}
	for name, got := range delivered(t, inv) {
		note, words := strings.Index(got, "target never observed"), strings.Index(got, "y y y")
		if note < 0 || words < 0 || note > words {
			t.Errorf("%s: the warning must come before the model's words:\n%.400s", name, got)
		}
	}
}

func asSlackJSON(t *testing.T, inv providers.Investigation) string {
	t.Helper()
	b, err := json.Marshal(slackMessage(inv))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
