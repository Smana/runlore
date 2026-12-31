// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/slackcard"
	"github.com/Smana/runlore/internal/thread"
)

const (
	// maxFailureRunes bounds the reason of a failed action posted to the channel. The
	// tail is kept: a wrapped error names the cause last.
	maxFailureRunes = 500
	// maxCardEdits bounds what is remembered about delivered cards. Reset past the cap,
	// like seenSet: an old card's buttons then answer "no longer pending".
	maxCardEdits = 1024
)

// cardEdits is what this server has changed on delivered cards. Each click carries the
// card as it was when clicked, so a rewrite that started from it alone would undo a
// change made since. mu is held while a card is posted, which keeps the posts in order.
type cardEdits struct {
	mu       sync.Mutex
	decided  map[string]string // approval id -> the line that replaced its buttons
	silenced map[string]string // message -> its silence marker
}

// current is the card of p with every change made here. Callers hold mu.
func (c *cardEdits) current(p slackInteraction) []map[string]any {
	blocks := p.Message.Blocks
	for id, result := range c.decided {
		blocks, _ = slackcard.Decided(blocks, id, result)
	}
	return blocks
}

func remember(m map[string]string, key, value string) map[string]string {
	if m == nil || len(m) >= maxCardEdits {
		m = map[string]string{}
	}
	m[key] = value
	return m
}

// messageKey names the clicked message, or "" when the payload does not.
func messageKey(p slackInteraction) string {
	if p.Message.TS == "" {
		return ""
	}
	return p.Channel.ID + "/" + p.Message.TS
}

// silenceCard marks the card of p as silenced, without undoing a decision.
func (s *Server) silenceCard(ctx context.Context, p slackInteraction, marker string) (slackcard.SilenceOutcome, error) {
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	blocks, outcome := slackcard.Silenced(s.cards.current(p), slackcard.SilenceActionID, marker)
	if outcome != slackcard.SilenceRewritten {
		return outcome, nil
	}
	if key := messageKey(p); key != "" {
		s.cards.silenced = remember(s.cards.silenced, key, marker)
	}
	return outcome, s.updateSlackBlocks(ctx, p.ResponseURL, p.Message.Text, blocks)
}

// decideCard replaces the buttons of one approval with result and keeps everything else.
// A card that cannot be rewritten is left alone, and the person is told the result.
func (s *Server) decideCard(ctx context.Context, p slackInteraction, id, result string) {
	s.cards.mu.Lock()
	defer s.cards.mu.Unlock()
	blocks, found := slackcard.Decided(s.cards.current(p), id, result)
	s.cards.decided = remember(s.cards.decided, id, result)
	if marker, ok := s.cards.silenced[messageKey(p)]; ok {
		if marked, outcome := slackcard.Silenced(blocks, slackcard.SilenceActionID, marker); outcome == slackcard.SilenceRewritten {
			blocks = marked
		}
	}
	if found {
		if err := s.updateSlackBlocks(ctx, p.ResponseURL, p.Message.Text, blocks); err == nil {
			return
		}
	}
	s.updateSlack(ctx, p.ResponseURL, result+"\n(the card could not be updated)", false)
}

// handleSlackDecision answers an Approve or Reject click. Only a decision that is
// accepted changes the card; everything else is answered to the person alone.
func (s *Server) handleSlackDecision(w http.ResponseWriter, r *http.Request, p slackInteraction) {
	click := p.Actions[0]
	id, verb := click.Value, "approve"
	if click.ActionID == slackcard.RejectActionID {
		verb = "reject"
	}
	private := func(ctx context.Context, text string) { s.updateSlack(ctx, p.ResponseURL, text, false) }
	if s.approvals == nil {
		w.WriteHeader(http.StatusOK)
		private(r.Context(), "❌ approvals not enabled")
		return
	}
	// Authorize the *user*, not just the Slack workspace: the signature proves origin,
	// the allowlist proves the clicker may decide on a cluster mutation. Reject too:
	// cancelling a remediation is a privileged decision.
	actor := verb + ":slack:" + p.User.ID
	if !s.approvers[p.User.ID] {
		s.log.Warn("slack "+verb+" denied: user not in allowlist", "user_id", p.User.ID, "user", p.User.Username)
		s.approvals.Refuse(id, actor, verb+" refused: not in the approver allowlist")
		w.WriteHeader(http.StatusOK)
		private(r.Context(), "❌ not authorized to "+verb+" (user not in approver allowlist)")
		return
	}
	who := slackcard.UserMention(p.User.ID)
	if verb == "reject" {
		w.WriteHeader(http.StatusOK)
		rejected, err := s.approvals.Reject(id, actor)
		if err != nil {
			private(r.Context(), "⚠️ "+notPending(err))
			return
		}
		s.decideCard(r.Context(), p, id, "🚫 rejected by "+who+": "+actionCode(rejected))
		return
	}
	// Slack wants an answer within 3 seconds, and an action can take far longer.
	started := s.actionDispatcher.Go(r.Context(), func(ctx context.Context) {
		done, err := s.approvals.Approve(ctx, id, actor)
		log := logging.WithCluster(s.log, done.Cluster)
		switch {
		case errors.Is(err, action.ErrNoPending):
			private(ctx, "⚠️ "+notPending(err))
		case err != nil:
			log.Warn("slack approve failed", "id", id, "user", p.User.Username, "err", err)
			s.postFailure(ctx, p.ResponseURL, id, who, done, err)
		default:
			result := "✅ approved by " + who + " — executed: " + actionCode(done)
			if done.Revert != nil && done.Revert.ResultURL != "" {
				result = "✅ approved by " + who + " — opened Draft revert PR for " + actionCode(done) + ": " +
					slackcard.EscapeMrkdwn(done.Revert.ResultURL)
			}
			log.Info("slack approval executed", "id", id, "user_id", p.User.ID, "user", p.User.Username, "op", done.Op)
			s.decideCard(ctx, p, id, result)
		}
	})
	w.WriteHeader(http.StatusOK)
	if !started {
		private(r.Context(), "⚠️ too many actions are running; try again")
	}
}

// postFailure tells the channel why an approved action did not succeed. The card keeps
// its buttons, so it can be approved again.
func (s *Server) postFailure(ctx context.Context, responseURL, id, who string, a providers.Action, cause error) {
	reason := []rune(thread.SafeErrorText(cause.Error()))
	if len(reason) > maxFailureRunes {
		reason = append([]rune("…"), reason[len(reason)-maxFailureRunes:]...)
	}
	text := "❌ " + actionCode(a) + " failed, approved by " + who + ": `" + slackcard.EscapeMrkdwn(string(reason)) + "`"
	if s.approvals.IsPending(id) {
		text += "\nYou can approve it again until it expires."
	}
	_ = s.postSlackResponse(ctx, responseURL, map[string]any{"replace_original": false, "response_type": "in_channel", "text": text})
}

// actionCode is the server's own words for an action, as inline code.
func actionCode(a providers.Action) string {
	return "`" + slackcard.EscapeMrkdwn(action.Describe(a)) + "`"
}

func notPending(err error) string {
	if errors.Is(err, action.ErrRunning) {
		return "this action is already running"
	}
	return fmt.Sprintf("this action is no longer pending: it was decided, it expired, or RunLore restarted (%s)", action.ErrNoPending)
}
