// SPDX-License-Identifier: Apache-2.0

package uiapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/redact"
)

const defaultComposioBaseURL = "https://backend.composio.dev/api/v3.1"

// ComposioStatus summarizes server-side Composio configuration without exposing API keys.
type ComposioStatus struct {
	Configured bool     `json:"configured"`
	Mode       string   `json:"mode"` // live_composio | sandbox_oauth
	BaseURL    string   `json:"base_url"`
	Toolkits   []string `json:"toolkits"`
}

// ComposioConfigureRequest stores a runtime COMPOSIO_API_KEY in server memory only.
type ComposioConfigureRequest struct {
	APIKey string `json:"api_key"`
}

// ComposioConnectRequest initiates a Composio managed OAuth connection or sandbox binding.
type ComposioConnectRequest struct {
	ConnectorID  string `json:"connector_id"`
	Toolkit      string `json:"toolkit"`
	UserID       string `json:"user_id,omitempty"`
	AuthConfigID string `json:"auth_config_id,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
}

// ComposioConnectResult returns the OAuth redirect URL (when live) and updated connector state.
type ComposioConnectResult struct {
	Mode        string        `json:"mode"`
	Toolkit     string        `json:"toolkit"`
	RedirectURL string        `json:"redirect_url,omitempty"`
	Connection  ConnectorView `json:"connection"`
	Message     string        `json:"message"`
}

var composioSupportedToolkits = []string{
	"slack", "github", "gitlab", "bitbucket", "pagerduty", "jira", "confluence",
	"notion", "sentry", "datadog", "microsoft_teams", "google_chat", "google_cloud_logging",
}

func (s *Service) composioAPIKey() string {
	s.mu.RLock()
	k := s.composioKey
	s.mu.RUnlock()
	if strings.TrimSpace(k) != "" {
		return strings.TrimSpace(k)
	}
	return strings.TrimSpace(os.Getenv("COMPOSIO_API_KEY"))
}

// GetComposioStatus reports whether a live COMPOSIO_API_KEY is configured server-side.
func (s *Service) GetComposioStatus() ComposioStatus {
	key := s.composioAPIKey()
	mode := "sandbox_oauth"
	if key != "" {
		mode = "live_composio"
	}
	return ComposioStatus{
		Configured: key != "",
		Mode:       mode,
		BaseURL:    defaultComposioBaseURL,
		Toolkits:   append([]string(nil), composioSupportedToolkits...),
	}
}

// ConfigureComposio stores an operator-supplied Composio API key in memory only and never echoes it back.
func (s *Service) ConfigureComposio(req ComposioConfigureRequest) ComposioStatus {
	s.mu.Lock()
	s.composioKey = strings.TrimSpace(req.APIKey)
	s.mu.Unlock()

	decision := "cleared"
	if strings.TrimSpace(req.APIKey) != "" {
		decision = "configured"
	}
	s.audit.Record("operator", "composio."+decision, "composio", decision, "server-memory credential update")
	s.emit("mcp_updated", "", map[string]string{"provider": "composio", "status": decision})
	return s.GetComposioStatus()
}

// ConnectViaComposio either calls Composio v3.1 connected_accounts when COMPOSIO_API_KEY
// is configured on the server, or performs a sandboxed local binding with a direct Composio setup link.
func (s *Service) ConnectViaComposio(ctx context.Context, req ComposioConnectRequest) (ComposioConnectResult, error) {
	toolkit := strings.TrimSpace(strings.ToLower(req.Toolkit))
	if toolkit == "" {
		return ComposioConnectResult{}, fmt.Errorf("composio toolkit slug is required")
	}
	connID := strings.TrimSpace(req.ConnectorID)
	if connID == "" {
		connID = toolkit
	}
	userID := strings.TrimSpace(req.UserID)
	if userID == "" {
		userID = "fulcrum-sre-workspace"
	}

	key := s.composioAPIKey()
	if key == "" {
		conn, err := s.SetConnectorState(ConnectorConnectRequest{
			ID:           connID,
			Connected:    true,
			AccountLabel: "composio:" + toolkit,
			Endpoint:     req.Endpoint,
		})
		if err != nil {
			return ComposioConnectResult{}, err
		}
		return ComposioConnectResult{
			Mode:        "sandbox_oauth",
			Toolkit:     toolkit,
			RedirectURL: fmt.Sprintf("https://dashboard.composio.dev/~/org/connect/apps/%s?source=mcp", url.PathEscape(toolkit)),
			Connection:  conn,
			Message:     "Connected in sandbox mode. Configure COMPOSIO_API_KEY in Connectors -> Composio for live OAuth links.",
		}, nil
	}

	authConfigID := strings.TrimSpace(req.AuthConfigID)
	if authConfigID == "" {
		discovered, err := fetchComposioAuthConfig(ctx, key, toolkit)
		if err != nil {
			return ComposioConnectResult{}, err
		}
		authConfigID = discovered
	}

	redirectURL, err := createComposioConnectionLink(ctx, key, authConfigID, userID)
	if err != nil {
		return ComposioConnectResult{}, err
	}

	conn, serr := s.SetConnectorState(ConnectorConnectRequest{
		ID:           connID,
		Connected:    true,
		AccountLabel: "composio:" + toolkit,
		Endpoint:     redirectURL,
	})
	if serr != nil {
		return ComposioConnectResult{}, serr
	}

	return ComposioConnectResult{
		Mode:        "live_composio",
		Toolkit:     toolkit,
		RedirectURL: redirectURL,
		Connection:  conn,
		Message:     "Live Composio OAuth Connect Link generated. Complete authorization in the opened tab.",
	}, nil
}

func fetchComposioAuthConfig(ctx context.Context, apiKey, toolkit string) (string, error) {
	u := defaultComposioBaseURL + "/auth_configs?toolkit_slug=" + url.QueryEscape(toolkit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("build composio auth_configs request: %w", err)
	}
	req.Header.Set("x-api-key", apiKey)

	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("query composio auth_configs: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("composio auth_configs HTTP %d: %s", resp.StatusCode, redact.Secrets(string(body)))
	}

	var parsed struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode composio auth_configs: %w", err)
	}
	if len(parsed.Items) == 0 || parsed.Items[0].ID == "" {
		return "", fmt.Errorf("no Composio auth_config found for toolkit %q (create one in dashboard.composio.dev first)", toolkit)
	}
	return parsed.Items[0].ID, nil
}

func createComposioConnectionLink(ctx context.Context, apiKey, authConfigID, userID string) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"auth_config": map[string]string{"id": authConfigID},
		"connection":  map[string]string{"user_id": userID},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, defaultComposioBaseURL+"/connected_accounts", bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("build composio connected_accounts request: %w", err)
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("create composio connected account: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("composio connected_accounts HTTP %d: %s", resp.StatusCode, redact.Secrets(string(body)))
	}

	var out struct {
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("decode composio connected_accounts: %w", err)
	}
	if out.RedirectURL == "" {
		return "", fmt.Errorf("composio did not return a redirect_url")
	}
	return out.RedirectURL, nil
}
