// SPDX-License-Identifier: Apache-2.0

package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRevertForgeMissing(t *testing.T) {
	fakeCluster(t, &recorder{})
	t.Setenv("TEST_TOKEN", "test-token")
	t.Setenv("TEST_REVERT_KEY", "")
	cfg := filepath.Join(t.TempDir(), "runlore.yaml")
	yaml := `server: {webhook_token_env: TEST_TOKEN}
actions:
  mode: approve
  approval_token_env: TEST_TOKEN
  audit_log_path: ` + filepath.Join(t.TempDir(), "audit.jsonl") + `
  revert_pr:
    enabled: true
    allowed_repos: [org/gitops]
    forge:
      github_app: {app_id: 1, installation_id: 2, private_key_env: TEST_REVERT_KEY}
`
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	err := RunServe("test", []string{"--config", cfg, "--addr", "127.0.0.1:0"})
	if err == nil || !strings.Contains(err.Error(), "revert_pr") || !strings.Contains(err.Error(), "TEST_REVERT_KEY") {
		t.Fatalf("serve = %v, want a refusal to start that says why", err)
	}
}
