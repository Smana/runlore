// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

func TestGitOpsCloneGitHubAppValid(t *testing.T) {
	t.Run("nil default when omitted", func(t *testing.T) {
		c := loadDoc(t, "gitops:\n  engine: flux\n")
		if c.GitOps.Clone.GitHubApp != nil {
			t.Fatalf("expected nil GitHubApp, got %+v", c.GitOps.Clone.GitHubApp)
		}
	})

	t.Run("nil default when clone block empty or github_app null", func(t *testing.T) {
		for _, doc := range []string{
			"gitops:\n  clone: {}\n",
			"gitops:\n  clone:\n    github_app: null\n",
		} {
			c := loadDoc(t, doc)
			if c.GitOps.Clone.GitHubApp != nil {
				t.Fatalf("%q: expected nil GitHubApp, got %+v", doc, c.GitOps.Clone.GitHubApp)
			}
		}
	})

	t.Run("single org minimal", func(t *testing.T) {
		c := loadDoc(t, `
gitops:
  clone:
    github_app:
      app_id: 12345
      private_key_env: GITOPS_CLONE_KEY
      installations:
        - owner: acme-corp
          installation_id: 67890
`)
		ga := c.GitOps.Clone.GitHubApp
		if ga == nil {
			t.Fatal("expected non-nil GitHubApp")
		}
		if ga.AppID != 12345 || ga.PrivateKeyEnv != "GITOPS_CLONE_KEY" {
			t.Fatalf("unexpected GitHubApp header: %+v", ga)
		}
		if len(ga.Installations) != 1 || ga.Installations[0].Owner != "acme-corp" || ga.Installations[0].InstallationID != 67890 {
			t.Fatalf("unexpected installations: %+v", ga.Installations)
		}
	})

	t.Run("multiple orgs with GHE subdomain isolation", func(t *testing.T) {
		c := loadDoc(t, `
gitops:
  clone:
    github_app:
      app_id: 42
      private_key_env: GHE_CLONE_KEY
      api_url: https://api.ghe.example.com
      git_host: ghe.example.com
      installations:
        - owner: platform-org
          installation_id: 1001
        - owner: apps.team_1
          installation_id: 1002
`)
		ga := c.GitOps.Clone.GitHubApp
		if ga == nil || len(ga.Installations) != 2 {
			t.Fatalf("expected 2 installations, got %+v", ga)
		}
		if ga.APIURL != "https://api.ghe.example.com" || ga.GitHost != "ghe.example.com" {
			t.Fatalf("unexpected api_url/git_host: %+v", ga)
		}
	})

	t.Run("unambiguous api_url variants without git_host", func(t *testing.T) {
		for _, apiURL := range []string{
			"https://api.github.com",
			"https://ghe.example.com/api/v3",
			"http://127.0.0.1:8080",
			"http://localhost:8080/api/v3",
			"http://ghe-mock.internal:8080",
		} {
			t.Run(apiURL, func(t *testing.T) {
				doc := "gitops:\n  clone:\n    github_app:\n" +
					"      app_id: 1\n" +
					"      private_key_env: KEY\n" +
					"      api_url: " + apiURL + "\n" +
					"      installations:\n" +
					"        - owner: acme\n" +
					"          installation_id: 2\n"
				if err := loadText(t, doc); err != nil {
					t.Fatalf("api_url %q must validate clean, got: %v", apiURL, err)
				}
			})
		}
	})
}

func TestGitOpsCloneGitHubAppInvalid(t *testing.T) {
	const dottedCapitalI = "\u0130"

	cases := []struct {
		name    string
		yaml    string
		wantSub []string
	}{
		{
			name: "present but empty block",
			yaml: "gitops:\n  clone:\n    github_app: {}\n",
			wantSub: []string{
				"gitops.clone.github_app.app_id",
				"gitops.clone.github_app.private_key_env",
				"gitops.clone.github_app.installations",
			},
		},
		{
			name: "zero app_id",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 0
      private_key_env: KEY
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.app_id"},
		},
		{
			name: "negative app_id",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: -3
      private_key_env: KEY
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.app_id"},
		},
		{
			name: "missing private_key_env",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.private_key_env"},
		},
		{
			name: "whitespace private_key_env",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: "   "
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.private_key_env"},
		},
		{
			name: "empty installations list",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      installations: []
`,
			wantSub: []string{"gitops.clone.github_app.installations"},
		},
		{
			name: "zero installation_id",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      installations:
        - owner: acme
          installation_id: 0
`,
			wantSub: []string{"gitops.clone.github_app.installations[0].installation_id"},
		},
		{
			name: "negative installation_id",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      installations:
        - owner: acme
          installation_id: -7
`,
			wantSub: []string{"gitops.clone.github_app.installations[0].installation_id"},
		},
		{
			name: "empty owner",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      installations:
        - owner: ""
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.installations[0].owner"},
		},
		{
			name: "owner with slash",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      installations:
        - owner: acme/repo
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.installations[0].owner"},
		},
		{
			name: "owner starting with dash",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      installations:
        - owner: -acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.installations[0].owner"},
		},
		{
			name: "owner with whitespace",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      installations:
        - owner: "acme corp"
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.installations[0].owner"},
		},
		{
			name: "duplicate owner case-insensitive",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      installations:
        - owner: Acme-Org
          installation_id: 10
        - owner: acme-org
          installation_id: 20
`,
			wantSub: []string{"gitops.clone.github_app.installations[1].owner", "duplicate"},
		},
		{
			name: "cleartext public api_url",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      api_url: http://ghe.example.com/api/v3
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.api_url"},
		},
		{
			name: "non-http scheme api_url",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      api_url: ftp://ghe.example.com
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.api_url"},
		},
		{
			name: "empty host api_url",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      api_url: https://
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.api_url"},
		},
		{
			name: "subdomain-isolated api_url without git_host",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      api_url: https://api.ghe.example.com
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.git_host"},
		},
		{
			name: "non-ASCII host in api_url",
			yaml: "gitops:\n  clone:\n    github_app:\n" +
				"      app_id: 1\n" +
				"      private_key_env: KEY\n" +
				"      api_url: https://g" + dottedCapitalI + "he.example.com/api/v3\n" +
				"      installations:\n" +
				"        - owner: acme\n" +
				"          installation_id: 10\n",
			wantSub: []string{"gitops.clone.github_app.api_url"},
		},
		{
			name: "git_host with scheme",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      git_host: https://ghe.example.com
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.git_host"},
		},
		{
			name: "git_host with port",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      git_host: ghe.example.com:8443
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.git_host"},
		},
		{
			name: "git_host with path",
			yaml: `
gitops:
  clone:
    github_app:
      app_id: 1
      private_key_env: KEY
      git_host: ghe.example.com/org
      installations:
        - owner: acme
          installation_id: 10
`,
			wantSub: []string{"gitops.clone.github_app.git_host"},
		},
		{
			name: "git_host with non-ASCII",
			yaml: "gitops:\n  clone:\n    github_app:\n" +
				"      app_id: 1\n" +
				"      private_key_env: KEY\n" +
				"      git_host: g" + dottedCapitalI + "thub.com\n" +
				"      installations:\n" +
				"        - owner: acme\n" +
				"          installation_id: 10\n",
			wantSub: []string{"gitops.clone.github_app.git_host"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := loadText(t, tc.yaml)
			if err == nil {
				t.Fatalf("expected error, loaded cleanly:\n%s", tc.yaml)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q does not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestGitOpsCloneRulesPresent(t *testing.T) {
	byPath := map[string]Rule{}
	for _, r := range Rules() {
		byPath[r.Path] = r
	}
	for _, path := range []string{
		"gitops.clone.github_app.app_id",
		"gitops.clone.github_app.installations.*.installation_id",
	} {
		r, ok := byPath[path]
		if !ok {
			t.Errorf("Rules() missing %q", path)
			continue
		}
		if r.Min == nil || *r.Min != 1 {
			t.Errorf("Rules()[%q].Min = %v, want 1", path, r.Min)
		}
	}
}
