// SPDX-License-Identifier: Apache-2.0

// Package templated is a config-only generic notifier: it renders a
// user-supplied Go text/template over notify.Payload and POSTs the result to
// any endpoint (Teams, Discord, ntfy, incident.io, …). One YAML block per
// target — no Go, no rebuild. The Investigation is already secret-redacted
// before any notifier runs (investigate.redactInvestigation), so templates
// only ever see redacted data.
package templated

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/httpx"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/providers"
)

// maxBody caps a rendered template. Oversize is an error, not a truncation —
// a truncated JSON/XML body is garbage to the receiver; failing loudly beats
// posting it.
const maxBody = 256 << 10

var funcs = template.FuncMap{
	// toJSON is the escaping-correct way to splice a value into a JSON body.
	"toJSON": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	},
	"mulPct": func(f float64) float64 { return f * 100 },
}

type instanceCfg struct {
	Name        string `yaml:"name"`
	URLEnv      string `yaml:"url_env"`
	TokenEnv    string `yaml:"token_env"`
	ContentType string `yaml:"content_type"`
	Template    string `yaml:"template"`
}

type instance struct {
	name        string
	url         string
	token       string
	contentType string
	tmpl        *template.Template
}

// Notifier fans one delivery out to every configured template instance.
//
// It deliberately does NOT implement providers.KBUpdateNotifier: an instance's
// template is written by the operator against notify.Payload, a finished
// investigation, and a knowledge-base update is not one — executed through that
// template it would render every field as a zero value and POST a finding with
// no title, verdict or confidence. Announcing one properly needs a second,
// separately configured template, which is a schema change rather than a
// method. Until then notify.Multi skips this sink for KB updates, and an
// operator wanting a machine-readable announcement has notify.webhook. See
// TestTemplatedDeliberatelyDoesNotAnnounceKBUpdates.
type Notifier struct {
	instances []instance
	client    *http.Client
}

var _ providers.Notifier = (*Notifier)(nil)

// Deliver renders and POSTs every enabled instance; a failing instance is
// reported but never blocks its siblings (errors are joined, mirroring
// notify.Multi one level down).
func (n *Notifier) Deliver(ctx context.Context, inv providers.Investigation) error {
	p := notify.NewPayload(inv)
	var errs []error
	for _, in := range n.instances {
		if err := n.deliverNamed(ctx, in, p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Destinations implements notify.FanOut: each instance is delivered and retried alone.
func (n *Notifier) Destinations() []providers.Notifier {
	out := make([]providers.Notifier, len(n.instances))
	for i, in := range n.instances {
		out[i] = destination{n: n, in: in}
	}
	return out
}

// destination is one instance seen as a notifier of its own.
type destination struct {
	n  *Notifier
	in instance
}

// Deliver implements providers.Notifier.
func (d destination) Deliver(ctx context.Context, inv providers.Investigation) error {
	return d.n.deliverNamed(ctx, d.in, notify.NewPayload(inv))
}

func (n *Notifier) deliverNamed(ctx context.Context, in instance, p notify.Payload) error {
	if err := n.deliverOne(ctx, in, p); err != nil {
		return fmt.Errorf("templated %q: %w", in.name, err)
	}
	return nil
}

func (n *Notifier) deliverOne(ctx context.Context, in instance, p notify.Payload) error {
	var buf bytes.Buffer
	if err := in.tmpl.Execute(&buf, p); err != nil {
		return fmt.Errorf("execute template: %w", err)
	}
	if buf.Len() > maxBody {
		return fmt.Errorf("rendered body %d bytes exceeds cap %d", buf.Len(), maxBody)
	}
	// Sanitized: a templated instance points at Teams/Discord/ntfy/incident.io,
	// whose incoming-webhook URL carries its secret in the PATH — the URL is the
	// credential. net/http's *url.Error prints that URL verbatim (it masks only a
	// userinfo password), and this error is logged at Error level by the delivery
	// path. Same treatment as the slack and webhook notifiers.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.url, &buf)
	if err != nil {
		return httpx.SanitizeURLError(err)
	}
	req.Header.Set("Content-Type", in.contentType)
	if in.token != "" {
		req.Header.Set("Authorization", "Bearer "+in.token)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return providers.Transient(httpx.SanitizeURLError(err), 0)
	}
	defer func() { httpx.Drain(resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return notify.TransientStatus(fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode)), resp)
	}
	return nil
}

// build decodes and validates the notify.templated block. Schema/template
// errors are returned (⇒ BuildEnabled fails ⇒ serve refuses to start); an
// instance whose url_env is unset is silently disabled (webhook parity).
func build(node yaml.Node) (*Notifier, error) {
	var cfgs []instanceCfg
	if err := node.Decode(&cfgs); err != nil {
		return nil, fmt.Errorf("templated: %w", err)
	}
	seen := map[string]bool{}
	var ins []instance
	for i, c := range cfgs {
		if c.Name == "" || c.URLEnv == "" || c.Template == "" {
			return nil, fmt.Errorf("templated[%d]: name, url_env and template are required", i)
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("templated: duplicate instance name %q", c.Name)
		}
		seen[c.Name] = true
		tmpl, err := template.New(c.Name).Funcs(funcs).Parse(c.Template)
		if err != nil {
			return nil, fmt.Errorf("templated %q: parse template: %w", c.Name, err)
		}
		url := os.Getenv(c.URLEnv)
		if url == "" {
			continue // env unset ⇒ this instance is disabled
		}
		ct := c.ContentType
		if ct == "" {
			ct = "application/json"
		}
		token := ""
		if c.TokenEnv != "" {
			token = os.Getenv(c.TokenEnv)
		}
		ins = append(ins, instance{name: c.Name, url: url, token: token, contentType: ct, tmpl: tmpl})
	}
	if len(ins) == 0 {
		return nil, nil // nothing enabled
	}
	return &Notifier{instances: ins, client: httpx.SecureClient(10 * time.Second)}, nil
}

func init() {
	notify.Register(notify.Descriptor{
		Name: "templated",
		Build: func(d notify.Deps) (providers.Notifier, error) {
			node, ok := d.Cfg.Notify.Extra["templated"]
			if !ok {
				return nil, nil
			}
			n, err := build(node)
			if err != nil || n == nil {
				return nil, err // typed-nil guard: never return (*Notifier)(nil) as a non-nil interface
			}
			return n, nil
		},
	})
}
