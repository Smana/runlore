// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/curator"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/source"
	"github.com/Smana/runlore/internal/source/pagerduty"
)

// warnIgnoredSettings warns about settings that load and are ignored or deprecated.
func warnIgnoredSettings(cfg *config.Config, log *slog.Logger) {
	if cfg.Investigation.RateLimit.MaxRequeues > 0 {
		log.Warn("investigation.rate_limit.max_requeues has no effect since 0.22; use max_wait")
	}
	if cfg.Network.URL != "" {
		log.Warn("config.network.url is deprecated; set config.network.provider=hubble and config.network.hubble.url")
	}
}

// CheckConfig does what `lore serve` does with a config file before it starts, and
// writes every warning and note to w. It returns what would stop the start.
//
// The environment a config names is rarely there where the check runs, in CI above
// all. A variable that is not set is a note, and the checks go on as if it were.
func CheckConfig(path string, w io.Writer) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	if err := checkServeClusters(cfg); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))

	missing, err := missingEnv(path)
	if err != nil {
		return err
	}
	for _, m := range missing {
		_, _ = fmt.Fprintf(w, "note: %s\n", m.note())
		if identifier.MatchString(m.name) {
			_ = os.Setenv(m.name, "set-by-config-check")
			defer func() { _ = os.Unsetenv(m.name) }()
		}
	}

	webhookToken := os.Getenv(cfg.Server.WebhookTokenEnv)
	if err := RequireWebhookAuth(cfg, webhookToken); err != nil {
		return err
	}
	pdSecret, pdEnabled := pagerduty.Secret(cfg.Sources)
	if err := RequirePagerDutyAuth(cfg, pdEnabled, pdSecret); err != nil {
		return err
	}

	// An unknown or malformed source stops the start. A stand-in value can be refused
	// for its shape, so with a variable missing this is only a note.
	quiet := slog.New(slog.DiscardHandler)
	built, err := source.BuildEnabled(source.Deps{Cfg: cfg, Log: quiet, Raw: cfg.Sources})
	if err != nil {
		return fmt.Errorf("build sources: %w", err)
	}
	sinks := 0
	switch notifiers, err := notify.BuildEnabled(notify.Deps{Cfg: cfg, Log: quiet}); {
	case err == nil:
		sinks = notifiers.Len()
	case len(missing) > 0:
		_, _ = fmt.Fprintf(w, "note: the notifiers were not checked, because a variable is not set: %v\n", err)
	default:
		return err
	}

	// A secret that is only missing here has its note already.
	if msg := SlackSigningSecretWarning(cfg, os.Getenv(cfg.Notify.Slack.SigningSecretEnv)); msg != "" {
		log.Warn(msg)
	}
	_, alertmanagerEnabled := cfg.Sources["alertmanager"]
	if msg := WebhookAuthWarning(alertmanagerEnabled, webhookToken, cfg.Actions.Mode); msg != "" {
		log.Warn(msg)
	}
	if msg := CostCeilingWithoutPricingWarning(cfg); msg != "" {
		log.Warn(msg)
	}
	if msg := RecallDecayWarning(cfg, ResolveCapableSource(built)); msg != "" {
		log.Warn(msg)
	}
	if msg := KBAnnounceInertWarning(cfg, sinks); msg != "" {
		log.Warn(msg)
	}
	if cfg.Model.Chat != nil && ModelConfigured(cfg) {
		if msg := config.ChatWithoutCaptureWarning(cfg); msg != "" {
			log.Warn(msg)
		}
	}
	warnIgnoredSettings(cfg, log)
	warnSilenceWithoutFeedback(cfg, log)
	if !ModelConfigured(cfg) {
		warnDatasourcesWithoutModel(cfg, log)
	}
	if cfg.Forge.KBRepo != "" {
		wireComparer(&curator.Curator{}, cfg, nil, log)
	}
	return nil
}

// identifier is what a variable can be called. printableName is narrower: a *_env
// setting may hold the secret itself, pasted by mistake, and tokens have lower case.
var (
	identifier    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	printableName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
)

type missingVar struct{ setting, name string }

func (m missingVar) note() string {
	if !printableName.MatchString(m.name) {
		return m.setting + " does not look like the name of an environment variable (it takes the name, not the " +
			"secret; the value is not shown), and nothing by it is set here"
	}
	return fmt.Sprintf("%s names %s, which is not set here", m.setting, m.name)
}

// missingEnv lists the *_env settings of the file whose variable is empty. It reads the
// file rather than the Config so that the blocks of sources and notifiers are included.
func missingEnv(path string) ([]missingVar, error) {
	text, err := os.ReadFile(path) //nolint:gosec // G304: path is the operator-supplied config file
	if err != nil {
		return nil, err
	}
	var doc any
	if err := yaml.Unmarshal(text, &doc); err != nil {
		return nil, err
	}
	var out []missingVar
	var walk func(at string, v any)
	walk = func(at string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				p := strings.TrimPrefix(at+"."+k, ".")
				if name, ok := child.(string); ok && strings.HasSuffix(k, "_env") {
					if name != "" && os.Getenv(name) == "" {
						out = append(out, missingVar{p, name})
					}
					continue
				}
				walk(p, child)
			}
		case []any:
			for i, child := range v {
				walk(fmt.Sprintf("%s[%d]", at, i), child)
			}
		}
	}
	walk("", doc)
	slices.SortFunc(out, func(a, b missingVar) int { return strings.Compare(a.setting, b.setting) })
	return out, nil
}
