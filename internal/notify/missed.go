// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"

	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/redact"
)

const (
	missedNamed     = 5   // alerts named in one message; the others are counted
	missedFieldSize = 200 // runes kept of each untrusted field
)

var (
	_ providers.MissedNotifier = (*Multi)(nil)
	_ providers.MissedNotifier = (*Slack)(nil)
	_ providers.MissedNotifier = (*SlackBot)(nil)
	_ providers.MissedNotifier = (*Matrix)(nil)
)

// DeliverMissed says through every sink that can that alerts were not investigated. It
// retries and returns errors as Deliver does.
func (m *Multi) DeliverMissed(ctx context.Context, missed providers.Missed) error {
	title := "Not investigated"
	if len(missed.Alerts) > 0 {
		title += ": " + missed.Alerts[0].Title
	}
	var errs []error
	for _, n := range m.destinations() {
		mn, ok := n.(providers.MissedNotifier)
		if !ok {
			continue
		}
		send := func(ctx context.Context) error { return mn.DeliverMissed(ctx, missed) }
		if err := send(ctx); err != nil {
			m.log.Error("delivery failed", "err", err)
			errs = append(errs, err)
			m.failed(n, title, "", send, err)
		}
	}
	return errors.Join(errs...)
}

// DeliverMissed implements providers.MissedNotifier.
func (s *Slack) DeliverMissed(ctx context.Context, m providers.Missed) error {
	return s.post(ctx, map[string]any{"text": slackMissed(m)})
}

// DeliverMissed implements providers.MissedNotifier.
func (s *SlackBot) DeliverMissed(ctx context.Context, m providers.Missed) error {
	_, err := s.post(ctx, map[string]any{"text": slackMissed(m)})
	return err
}

// DeliverMissed implements providers.MissedNotifier.
func (m *Matrix) DeliverMissed(ctx context.Context, missed providers.Missed) error {
	plain := renderMissed(missed, func(s string) string { return s }, func(s string) string { return s })
	formatted := renderMissed(missed, html.EscapeString, func(s string) string { return "<strong>" + s + "</strong>" })
	_, err := m.send(ctx, m.roomID, map[string]any{
		"msgtype":        "m.notice",
		"body":           escapeMatrixReply(plain),
		"format":         "org.matrix.custom.html",
		"formatted_body": strings.ReplaceAll(formatted, "\n", "<br/>"),
	})
	return err
}

func slackMissed(m providers.Missed) string {
	return renderMissed(m, escapeMrkdwn, func(s string) string { return "*" + s + "*" })
}

// renderMissed writes the message for one transport. Every field is redacted, cut, kept on
// one line and passed through escape; bold is applied to the escaped title.
func renderMissed(m providers.Missed, escape, bold func(string) string) string {
	clean := func(s string) string {
		return escape(truncate(strings.Join(strings.Fields(redact.Secrets(s)), " "), missedFieldSize))
	}
	named := m.Alerts[:min(len(m.Alerts), missedNamed)]
	more := m.More + len(m.Alerts) - len(named)
	lines := make([]string, 0, len(named)+2)
	for _, a := range named {
		line := bold(clean(a.Title))
		if a.Resource != "" {
			line += " (" + clean(a.Resource) + ")"
		}
		if a.Reason != "" {
			line += ", because " + clean(a.Reason)
		}
		lines = append(lines, line+".")
	}
	if len(lines) == 1 && more == 0 {
		return "⚠️ Not investigated: " + lines[0]
	}
	for i := range lines {
		lines[i] = "• " + lines[i]
	}
	if more > 0 {
		lines = append(lines, fmt.Sprintf("and %d more", more))
	}
	return "⚠️ Not investigated:\n" + strings.Join(lines, "\n")
}
