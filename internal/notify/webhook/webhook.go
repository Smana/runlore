// SPDX-License-Identifier: Apache-2.0

// Package webhook is a generic outgoing-webhook notifier: it POSTs each
// investigation's findings as JSON to an operator-configured URL. It exists as
// much to prove RunLore's notifier extensibility (drop one self-registering
// file) as to be useful in production.
//
// To enable, add one block under notify: in your values.yaml:
//
//	webhook:
//	  url_env: RUNLORE_WEBHOOK_NOTIFY_URL   # POST findings JSON to this URL
//
// Adding a notifier is "drop a self-registering file under internal/notify/<name>/
// + a blank import in main" — zero edits to config.Config.
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/Smana/runlore/internal/httpx"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/providers"
)

// Notifier POSTs investigation findings as JSON to a configured URL.
type Notifier struct {
	url    string
	client *http.Client
}

// New builds a webhook Notifier for the given URL.
func New(url string) *Notifier {
	return &Notifier{url: url, client: httpx.SecureClient(10 * time.Second)}
}

var _ providers.Notifier = (*Notifier)(nil)

// payload aliases the exported notify.Payload so the delivery wire format has a
// single definition (notify.Payload) while the webhook tests keep decoding into
// the package-local name.
type payload = notify.Payload

// Deliver marshals the investigation to JSON and POSTs it to the configured URL.
func (n *Notifier) Deliver(ctx context.Context, inv providers.Investigation) error {
	return n.post(ctx, notify.NewPayload(inv))
}

// post marshals v and POSTs it to the configured URL, shared by Deliver and
// DeliverKBUpdate so both deliveries get the same transport handling — and the
// same error sanitizing, which is the part that must not be re-derived.
func (n *Notifier) post(ctx context.Context, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// Sanitized: the configured URL can itself be the credential — a Discord/Teams/
	// Slack-compatible incoming webhook carries its secret in the path — and
	// net/http's *url.Error prints the URL verbatim (it masks only a userinfo
	// password). This error is logged at Error level by the delivery path.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return httpx.SanitizeURLError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return providers.Transient(httpx.SanitizeURLError(err), 0)
	}
	defer func() { httpx.Drain(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return notify.TransientStatus(&deliverError{status: resp.StatusCode}, resp)
	}
	return nil
}

type deliverError struct{ status int }

func (e *deliverError) Error() string {
	return fmt.Sprintf("webhook notify: HTTP %d %s", e.status, http.StatusText(e.status))
}

// cfg is the YAML schema for the notify.webhook block.
type cfg struct {
	URLEnv string `yaml:"url_env"`
}

func init() {
	notify.Register(notify.Descriptor{
		Name: "webhook",
		Build: func(d notify.Deps) (providers.Notifier, error) {
			node, ok := d.Cfg.Notify.Extra["webhook"]
			if !ok {
				return nil, nil // not configured
			}
			var c cfg
			if err := node.Decode(&c); err != nil {
				return nil, err
			}
			if c.URLEnv == "" {
				return nil, nil
			}
			url := os.Getenv(c.URLEnv)
			if url == "" {
				return nil, nil
			}
			return New(url), nil
		},
	})
}

var _ providers.KBUpdateNotifier = (*Notifier)(nil)

// DeliverKBUpdate POSTs a landed knowledge-base write to the configured URL as
// JSON (providers.KBUpdateNotifier).
//
// Implemented deliberately, and this is the sink the event was shaped for: a
// programmatic receiver — an incident tool, a changelog, an index — wants the
// whole record, which is why providers.KBUpdate carries the note at the length
// it was written rather than a chat-sized preview. Declining the capability
// would also be invisible: notify.Multi SKIPS a notifier that does not
// implement it, so an operator who turned announce_kb_updates on would get
// silence from the one sink built to receive it.
//
// It shares Deliver's endpoint, so the body carries an "event" discriminator —
// see notify.KBUpdatePayload for why, and for why the untrusted fields go out
// verbatim here rather than escaped.
//
// up.Delivery is ignored, deliberately: an HTTP endpoint has no thread to route
// into, so a thread-routed announcement reaches it exactly as a channel-routed
// one does. That is the fallback providers.KBDelivery documents, and this is the
// sink it matters most for — an index or an incident tool must not stop being
// fed because a chat destination changed.
func (n *Notifier) DeliverKBUpdate(ctx context.Context, up providers.KBUpdate) error {
	return n.post(ctx, notify.NewKBUpdatePayload(up))
}
