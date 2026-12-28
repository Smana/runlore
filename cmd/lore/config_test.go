// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigCheck(t *testing.T) {
	t.Setenv("CHECK_TOKEN", "s3cr3t-value")
	const good = "model: {provider: anthropic, model: m}\nserver: {webhook_token_env: CHECK_TOKEN}\n"
	const slackButtons = good + "outcome: {ledger_path: /tmp/o.jsonl}\nnotify:\n  silence: {windows: [1h, 4h], max_window: 4h}\n" +
		"  slack: {webhook_url_env: CHECK_UNSET_HOOK, silence_button: true, "
	for name, tc := range map[string]struct {
		config string
		code   int
		want   []string
	}{
		"a good file": {good, 0, []string{"would start"}},
		"a bad file": {"gitops: {engine: argo}\nlogging: {level: verbose}\nactions: {mode: approve}\n", 1,
			[]string{"gitops.engine", "logging.level", "approval_token_env"}},
		"a missing secret": {
			"model: {provider: anthropic, model: m, api_key_env: CHECK_UNSET_KEY}\nserver: {webhook_token_env: CHECK_UNSET_TOKEN}\n",
			0, []string{"note: model.api_key_env names CHECK_UNSET_KEY", "note: server.webhook_token_env names CHECK_UNSET_TOKEN"}},
		"a start-up warning": {good + "investigation: {max_cost_per_investigation: 1}\n", 0,
			[]string{"level=WARN", "max_cost_per_investigation"}},
		// Missing here says nothing about the cluster, so it is a note and not a warning.
		"a Slack button whose secret is not set here": {
			slackButtons + "signing_secret_env: CHECK_UNSET_SIGNING}\n",
			0, []string{"note: notify.slack.signing_secret_env names CHECK_UNSET_SIGNING"}},
		"a model with no webhook token": {"model: {provider: anthropic, model: m}\n", 1, []string{"unauthenticated"}},
		"an unknown source":             {"sources: {alertmanagr: {}}\n", 1, []string{"alertmanagr"}},
		"a secret where a name belongs": {"model: {base_url: \"http://m\", api_key_env: sk-pasted-by-mistake}\nserver: {webhook_token_env: CHECK_TOKEN}\n",
			0, []string{"model.api_key_env does not look like the name"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "runlore.yaml")
			if err := os.WriteFile(f, []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, errOut bytes.Buffer
			code := runConfig([]string{"check", "--config", f}, &out, &errOut)
			all := out.String() + errOut.String()
			if code != tc.code {
				t.Fatalf("exit %d, want %d:\n%s", code, tc.code, all)
			}
			for _, want := range tc.want {
				if !strings.Contains(all, want) {
					t.Errorf("output does not say %q:\n%s", want, all)
				}
			}
			if strings.Contains(all, "buttons cannot work") {
				t.Errorf("a secret that is only missing here must not be a warning:\n%s", all)
			}
			for _, secret := range []string{"s3cr3t-value", "sk-pasted-by-mistake"} {
				if strings.Contains(all, secret) {
					t.Errorf("output prints a secret:\n%s", all)
				}
			}
		})
	}
	for _, args := range [][]string{nil, {"check"}, {"show"}, {"check", "--nope"}, {"check", "--config", "a", "b"}} {
		var out, errOut bytes.Buffer
		if code := runConfig(args, &out, &errOut); code != 2 {
			t.Errorf("runConfig(%q) = %d, want 2", args, code)
		}
	}
}
