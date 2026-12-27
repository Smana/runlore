// SPDX-License-Identifier: Apache-2.0

package thread

import (
	"context"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

func TestChatWithoutForcing(t *testing.T) {
	const answer = `{"reply":"yes","kb_note":"a fact"}`
	model := &fakeChatModel{resp: providers.CompletionResponse{Text: answer}}
	reply, ok := (&Chat{Model: model, Log: silentLog()}).Answer(context.Background(), Context{}, "alice", "why?")
	if !ok || reply != (ChatReply{Reply: "yes", KBNote: "a fact"}) || model.calls != 1 {
		t.Fatalf("ok=%v reply=%+v calls=%d", ok, reply, model.calls)
	}
}

// The second request of a message is one more call against the hourly ceilings.
func TestChatSecondAskObeysTheBudget(t *testing.T) {
	for name, c := range map[string]struct {
		ceiling, calls int
		tokens         int64
	}{
		"room for two": {ceiling: 2, calls: 2, tokens: 220},
		"room for one": {ceiling: 1, calls: 1, tokens: 110},
	} {
		t.Run(name, func(t *testing.T) {
			model := &fakeChatModel{resp: providers.CompletionResponse{Text: "I think so.",
				Usage: providers.Usage{InputTokens: 100, OutputTokens: 10}}}
			budget := NewBudget(c.ceiling, 1_000_000, time.Hour, silentLog())
			chat := &Chat{Model: model, Budget: budget, Log: silentLog()}
			if _, ok := chat.Answer(context.Background(), Context{}, "alice", "why?"); ok {
				t.Fatal("prose is not a reply")
			}
			calls, tokens := budget.Remaining()
			if model.calls != c.calls || calls != c.ceiling-c.calls || 1_000_000-tokens != c.tokens {
				t.Fatalf("model calls=%d, remaining calls=%d, charged=%d", model.calls, calls, 1_000_000-tokens)
			}
		})
	}
}
