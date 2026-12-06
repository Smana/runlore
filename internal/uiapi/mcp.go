// SPDX-License-Identifier: Apache-2.0

package uiapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Smana/runlore/internal/investigate"
	"github.com/Smana/runlore/internal/kbmcp"
	"github.com/Smana/runlore/internal/mcp"
	"github.com/Smana/runlore/internal/redact"
)

// MCPToolView describes one clickable tool exposed by a connected MCP server.
type MCPToolView struct {
	Name        string          `json:"name"`
	FullName    string          `json:"full_name"` // e.g. server__tool
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	Enabled     bool            `json:"enabled"`
	SampleArgs  string          `json:"sample_args"`
}

// MCPServerView describes a connected MCP server (built-in local or remote HTTP).
type MCPServerView struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Transport   string        `json:"transport"` // builtin | streamable-http
	URL         string        `json:"url"`
	Status      string        `json:"status"` // connected | error
	LastError   string        `json:"last_error,omitempty"`
	ConnectedAt string        `json:"connected_at"`
	Tools       []MCPToolView `json:"tools"`
}

// ConnectorView summarizes one external integration surface in Fulcrum.
type ConnectorView struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Category     string `json:"category"`
	Status       string `json:"status"` // connected | simulated | ready
	Detail       string `json:"detail"`
	ConfigHint   string `json:"config_hint"`
	Endpoint     string `json:"endpoint,omitempty"`
	IconPath     string `json:"icon_path,omitempty"`
	AccountLabel string `json:"account_label,omitempty"`
	ConnectedAt  string `json:"connected_at,omitempty"`
	ComposioSlug string `json:"composio_slug,omitempty"`
}

// ConnectorConnectRequest updates a built-in connector's workspace binding in memory.
type ConnectorConnectRequest struct {
	ID           string `json:"id"`
	Connected    bool   `json:"connected"`
	Endpoint     string `json:"endpoint,omitempty"`
	AccountLabel string `json:"account_label,omitempty"`
}

type connectorOverride struct {
	Connected    bool
	Endpoint     string
	AccountLabel string
	ConnectedAt  string
}

// MCPCallResult holds the response from clicking and running an MCP tool in the UI.
type MCPCallResult struct {
	ServerID   string `json:"server_id"`
	Tool       string `json:"tool"`
	DurationMs int64  `json:"duration_ms"`
	Output     string `json:"output"`
	Error      string `json:"error,omitempty"`
	Timestamp  string `json:"timestamp"`
}

type managedMCPServer struct {
	view        MCPServerView
	client      *mcp.Client
	remoteTools map[string]mcp.RemoteTool
	enabled     map[string]bool
	localTools  map[string]mcp.Tool
}

func (s *Service) initBuiltinMCP() {
	srv := mcp.NewServer("runlore-workbench", "dev", s.log)
	localMap := make(map[string]mcp.Tool)

	register := func(t mcp.Tool) {
		srv.AddTool(t)
		localMap[t.Name] = t
	}

	for _, kt := range kbmcp.Tools(s.catalog) {
		register(kt)
	}

	register(mcp.Tool{
		Name:        "gitops_what_changed",
		Description: "Inspect recent GitOps commits and unified YAML diffs for a namespace (e.g. boutique, apps, demo, tooling, monitoring).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"namespace":{"type":"string","description":"Kubernetes namespace to inspect"}},"required":["namespace"]}`),
		Handler: func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Namespace string `json:"namespace"`
			}
			_ = json.Unmarshal(args, &in)
			ns := strings.TrimSpace(in.Namespace)
			var out []string
			for _, f := range builtinScenarios() {
				if ns == "" || strings.EqualFold(f.Spec.Namespace, ns) {
					if diff := f.Tools["what_changed"]; diff != "" {
						out = append(out, fmt.Sprintf("[%s / %s]\n%s", f.Spec.Namespace, f.Spec.Workload, diff))
					}
				}
			}
			if len(out) == 0 {
				return fmt.Sprintf("No GitOps changes found for namespace %q", ns), nil
			}
			return strings.Join(out, "\n\n"), nil
		},
	})

	register(mcp.Tool{
		Name:        "runlore_incidents",
		Description: "List recent RunLore investigations, verdicts, confidence scores, and KB PR links.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer","description":"Maximum incidents to return (default 10)"}}}`),
		Handler: func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Limit int `json:"limit"`
			}
			_ = json.Unmarshal(args, &in)
			if in.Limit <= 0 {
				in.Limit = 10
			}
			incs := s.ListIncidents()
			if len(incs) > in.Limit {
				incs = incs[:in.Limit]
			}
			type summary struct {
				ID         string  `json:"id"`
				Title      string  `json:"title"`
				Workload   string  `json:"workload"`
				Status     string  `json:"status"`
				Verdict    string  `json:"verdict"`
				Confidence float64 `json:"confidence"`
				Recalled   bool    `json:"recalled"`
			}
			rows := make([]summary, 0, len(incs))
			for _, inc := range incs {
				rows = append(rows, summary{
					ID:         inc.ID,
					Title:      inc.Title,
					Workload:   inc.Namespace + "/" + inc.Workload,
					Status:     inc.Status,
					Verdict:    inc.Verdict,
					Confidence: inc.Confidence,
					Recalled:   inc.Recalled,
				})
			}
			b, _ := json.MarshalIndent(rows, "", "  ")
			return string(b), nil
		},
	})

	views := make([]MCPToolView, 0, len(localMap))
	enabled := make(map[string]bool, len(localMap))
	names := make([]string, 0, len(localMap))
	for name := range localMap {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		t := localMap[name]
		enabled[name] = true
		views = append(views, MCPToolView{
			Name:        t.Name,
			FullName:    "runlore-local__" + t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
			Enabled:     true,
			SampleArgs:  sampleArgsForTool(t.Name),
		})
	}

	s.mcpServer = srv
	s.mcpConns["runlore-local"] = &managedMCPServer{
		view: MCPServerView{
			ID:          "runlore-local",
			Name:        "Fulcrum Built-in MCP Server",
			Transport:   "builtin",
			URL:         "/mcp",
			Status:      "connected",
			ConnectedAt: time.Now().UTC().Format(time.RFC3339),
			Tools:       views,
		},
		enabled:    enabled,
		localTools: localMap,
	}
}

// MCPHandler returns RunLore's streamable-HTTP MCP server for mounting at /mcp.
func (s *Service) MCPHandler() http.Handler {
	return s.mcpServer
}

// ListConnectors returns the status of RunLore's platform connectors and MCP servers.
func (s *Service) ListConnectors() ([]ConnectorView, []MCPServerView) {
	st := s.State()
	geminiStatus := "simulated"
	geminiDetail := "Offline deterministic replay active (set GEMINI_API_KEY for live Gemini API)"
	if st.GeminiConfigured {
		geminiStatus = "connected"
		geminiDetail = fmt.Sprintf("Live Gemini API (%s) via streamGenerateContent + 429 retry", st.GeminiModel)
	}
	slackStatus := "simulated"
	slackDetail := "Interactive Block Kit Mirror active (set SLACK_WEBHOOK_URL for live channel delivery)"
	if st.SlackLive {
		slackStatus = "connected"
		slackDetail = "Live Slack incoming webhook + Block Kit mirror active"
	}
	forgeStatus := "simulated"
	forgeDetail := "Local OKF PR & catalog simulator active (threatcheck + kbvalidate gated)"
	if st.ForgeLive {
		forgeStatus = "connected"
		forgeDetail = "Live GitHub/GitLab forge connected"
	}

	compStatus := s.GetComposioStatus()
	compState := "ready"
	compDetail := "Managed OAuth & 250+ MCP toolkits (Slack, GitHub, PagerDuty, Jira, Datadog, Sentry)"
	if compStatus.Configured {
		compState = "connected"
		compDetail = "Live Composio v3.1 API connected for 1-click OAuth & MCP toolkits"
	}

	connectors := []ConnectorView{
		{
			ID:         "composio",
			Name:       "Composio Managed Auth",
			Category:   "AI & Control",
			Status:     compState,
			Detail:     compDetail,
			ConfigHint: "COMPOSIO_API_KEY=... (1-click OAuth via backend.composio.dev/api/v3.1)",
		},
		{
			ID:         "gemini",
			Name:       "Google Gemini API",
			Category:   "AI & Control",
			Status:     geminiStatus,
			Detail:     geminiDetail,
			ConfigHint: "GEMINI_API_KEY=... (RUNLORE_GEMINI_MODEL=gemini-2.5-flash)",
			IconPath:   "/logos/google.svg",
		},
		{
			ID:         "mcp-server",
			Name:       "Fulcrum MCP Server (/mcp)",
			Category:   "AI & Control",
			Status:     "connected",
			Detail:     "Exposes kb_search, kb_get, gitops_what_changed, and runlore_incidents over Streamable HTTP",
			ConfigHint: "POST /mcp (JSON-RPC 2.0) or `lore mcp`",
			Endpoint:   "/mcp",
		},
		{
			ID:         "kubectl",
			Name:       "Kubernetes & GitOps",
			Category:   "Infrastructure",
			Status:     "connected",
			Detail:     "Deep pod, Deployment, Event, and Flux/ArgoCD GitOps diff inspection inside namespaces",
			ConfigHint: "gitops.engine: flux | argocd in runlore.yaml",
			IconPath:   "/logos/kubernetes.svg",
		},
		{
			ID:           "gcp",
			Name:         "Google Cloud",
			Category:     "Infrastructure",
			Status:       "ready",
			Detail:       "GKE clusters, Cloud Logging (via Composio), Cloud Monitoring, and Vertex AI",
			ConfigHint:   "GOOGLE_APPLICATION_CREDENTIALS or Composio google_cloud_logging",
			IconPath:     "/logos/gcp.svg",
			ComposioSlug: "google_cloud_logging",
		},
		{
			ID:         "aws",
			Name:       "AWS & CloudWatch",
			Category:   "Infrastructure",
			Status:     "ready",
			Detail:     "EKS clusters, EC2/ALB metrics, CloudWatch SNS alarms, and IAM change tracking",
			ConfigHint: "AWS_ROLE_ARN or OIDC federated role",
			IconPath:   "/logos/aws.ico",
		},
		{
			ID:         "azure",
			Name:       "Microsoft Azure",
			Category:   "Infrastructure",
			Status:     "ready",
			Detail:     "AKS clusters, Azure Monitor metrics, App Gateway logs, and resource locks",
			ConfigHint: "AZURE_TENANT_ID + federated identity",
			IconPath:   "/logos/azure.ico",
		},
		{
			ID:         "cloudflare",
			Name:       "Cloudflare",
			Category:   "Infrastructure",
			Status:     "ready",
			Detail:     "Edge WAF events, DNS records, Workers error spikes, and origin 502 triage",
			ConfigHint: "CF_API_TOKEN (read-only zone scope)",
			IconPath:   "/logos/cloudflare.svg",
		},
		{
			ID:         "tailscale",
			Name:       "Tailscale",
			Category:   "Infrastructure",
			Status:     "ready",
			Detail:     "Tailnet node reachability, ACL diffs, and subnet router health checks",
			ConfigHint: "TAILSCALE_OAUTH_CLIENT_ID",
			IconPath:   "/logos/tailscale.svg",
		},
		{
			ID:         "grafana",
			Name:       "Grafana & Prometheus",
			Category:   "Monitoring",
			Status:     "connected",
			Detail:     "PromQL time-series anomaly queries, Tempo traces, and alert rule evaluation",
			ConfigHint: "metrics.url / GRAFANA_URL + read token",
			IconPath:   "/logos/grafana.svg",
		},
		{
			ID:           "datadog",
			Name:         "Datadog",
			Category:     "Monitoring",
			Status:       "ready",
			Detail:       "Bring Datadog logs, APM flamegraphs, and monitor alerts into Fulcrum investigations",
			ConfigHint:   "DD_API_KEY + DD_APP_KEY",
			IconPath:     "/logos/datadog.svg",
			ComposioSlug: "datadog",
		},
		{
			ID:         "elastic",
			Name:       "Elastic Cloud",
			Category:   "Monitoring",
			Status:     "ready",
			Detail:     "Query Elasticsearch structured logs, Kibana alerting rules, and index anomalies",
			ConfigHint: "ELASTIC_CLOUD_ID + API key",
			IconPath:   "/logos/elastic.svg",
		},
		{
			ID:         "splunk",
			Name:       "Splunk",
			Category:   "Monitoring",
			Status:     "ready",
			Detail:     "SPL log search, saved alerts, and correlation searches across microservice clusters",
			ConfigHint: "SPLUNK_BASE_URL + bearer token",
			IconPath:   "/logos/splunk.svg",
		},
		{
			ID:           "sentry",
			Name:         "Sentry",
			Category:     "Monitoring",
			Status:       "ready",
			Detail:       "Stacktraces, regression commits, and release error spikes correlated with rollouts",
			ConfigHint:   "SENTRY_AUTH_TOKEN + org slug",
			IconPath:     "/logos/sentry.svg",
			ComposioSlug: "sentry",
		},
		{
			ID:         "dynatrace",
			Name:       "Dynatrace",
			Category:   "Monitoring",
			Status:     "ready",
			Detail:     "Davis problem notifications, Smartscape topology, and distributed trace spans",
			ConfigHint: "DT_ENV_URL + API token",
			IconPath:   "/logos/dynatrace.svg",
		},
		{
			ID:         "newrelic",
			Name:       "New Relic",
			Category:   "Monitoring",
			Status:     "ready",
			Detail:     "NRQL metrics, logs, distributed traces, and NerdGraph alert issue webhooks",
			ConfigHint: "NEW_RELIC_API_KEY + account ID",
			IconPath:   "/logos/newrelic.svg",
		},
		{
			ID:         "netdata",
			Name:       "Netdata",
			Category:   "Monitoring",
			Status:     "ready",
			Detail:     "Per-second node telemetry, cgroup saturation, and kernel network drop metrics",
			ConfigHint: "NETDATA_CLOUD_TOKEN",
			IconPath:   "/logos/netdata.svg",
		},
		{
			ID:         "coroot",
			Name:       "Coroot",
			Category:   "Monitoring",
			Status:     "ready",
			Detail:     "eBPF service maps, continuous profiling, and SLO burn rate diagnostics",
			ConfigHint: "COROOT_URL + API token",
			IconPath:   "/logos/coroot.svg",
		},
		{
			ID:         "thousandeyes",
			Name:       "ThousandEyes",
			Category:   "Monitoring",
			Status:     "ready",
			Detail:     "BGP path visualization, synthetic DNS/HTTP probes, and Internet outage detection",
			ConfigHint: "THOUSANDEYES_BEARER_TOKEN",
			IconPath:   "/logos/thousandeyes.svg",
		},
		{
			ID:           "pagerduty",
			Name:         "PagerDuty",
			Category:     "Incident Management",
			Status:       "ready",
			Detail:       "Trigger grounded Fulcrum RCA directly from PagerDuty v3 webhooks and sync notes",
			ConfigHint:   "PAGERDUTY_WEBHOOK_SECRET",
			IconPath:     "/logos/pagerduty.svg",
			ComposioSlug: "pagerduty",
		},
		{
			ID:         "opsgenie",
			Name:       "OpsGenie / JSM",
			Category:   "Incident Management",
			Status:     "ready",
			Detail:     "On-call schedule lookup, alert deduplication, and automated responder comments",
			ConfigHint: "OPSGENIE_API_KEY",
			IconPath:   "/logos/opsgenie.svg",
		},
		{
			ID:         "incidentio",
			Name:       "incident.io",
			Category:   "Incident Management",
			Status:     "ready",
			Detail:     "Automatic severity-filtered RCA dispatch and timeline sync to incident channels",
			ConfigHint: "INCIDENT_IO_API_KEY",
			IconPath:   "/logos/incidentio.svg",
		},
		{
			ID:         "servicenow",
			Name:       "ServiceNow",
			Category:   "Incident Management",
			Status:     "ready",
			Detail:     "Investigate P1/P2 ITSM tickets and write verified root-cause work notes",
			ConfigHint: "SERVICENOW_INSTANCE + OAuth token",
			IconPath:   "/logos/servicenow.svg",
		},
		{
			ID:         "bigpanda",
			Name:       "BigPanda",
			Category:   "Incident Management",
			Status:     "ready",
			Detail:     "Ingest correlated alert clusters and attach RunLore change provenance",
			ConfigHint: "BIGPANDA_API_KEY",
			IconPath:   "/logos/bigpanda.svg",
		},
		{
			ID:           "github",
			Name:         "GitHub & KB Forge",
			Category:     "Development",
			Status:       forgeStatus,
			Detail:       forgeDetail,
			ConfigHint:   "forge.provider: github + forge.kb_repo in runlore.yaml",
			IconPath:     "/logos/github.svg",
			ComposioSlug: "github",
		},
		{
			ID:           "gitlab",
			Name:         "GitLab",
			Category:     "Development",
			Status:       "ready",
			Detail:       "Merge request diffs, CI pipeline failures, and OKF KB PR curation",
			ConfigHint:   "GITLAB_TOKEN + project path",
			IconPath:     "/logos/gitlab.svg",
			ComposioSlug: "gitlab",
		},
		{
			ID:           "bitbucket",
			Name:         "Bitbucket",
			Category:     "Development",
			Status:       "ready",
			Detail:       "Browse repository commits, deployment PRs, and code regressions",
			ConfigHint:   "BITBUCKET_APP_PASSWORD",
			IconPath:     "/logos/bitbucket.svg",
			ComposioSlug: "bitbucket",
		},
		{
			ID:         "jenkins",
			Name:       "Jenkins",
			Category:   "CI/CD",
			Status:     "ready",
			Detail:     "Inspect failing pipeline stages, console logs, and recent deployment builds",
			ConfigHint: "JENKINS_URL + read token",
			IconPath:   "/logos/jenkins.svg",
		},
		{
			ID:         "spinnaker",
			Name:       "Spinnaker",
			Category:   "CI/CD",
			Status:     "ready",
			Detail:     "Correlate canary rollouts and continuous delivery pipelines with latency spikes",
			ConfigHint: "SPINNAKER_GATE_URL",
			IconPath:   "/logos/spinnaker.svg",
		},
		{
			ID:           "slack",
			Name:         "Slack ChatOps",
			Category:     "Communication",
			Status:       slackStatus,
			Detail:       slackDetail,
			ConfigHint:   "SLACK_WEBHOOK_URL=... or notify.slack in runlore.yaml",
			Endpoint:     "/slack/interactions",
			IconPath:     "/logos/slack.png",
			ComposioSlug: "slack",
		},
		{
			ID:           "teams",
			Name:         "Microsoft Teams",
			Category:     "Communication",
			Status:       "ready",
			Detail:       "Adaptive Cards for @fulcrum mentions, incident routing, and human approvals",
			ConfigHint:   "TEAMS_WEBHOOK_URL or Bot App ID",
			IconPath:     "/logos/teams.svg",
			ComposioSlug: "microsoft_teams",
		},
		{
			ID:           "google-chat",
			Name:         "Google Chat",
			Category:     "Communication",
			Status:       "ready",
			Detail:       "Post grounded incident summaries and threaded follow-ups into Google Workspace spaces",
			ConfigHint:   "GOOGLE_CHAT_WEBHOOK_URL",
			IconPath:     "/logos/google-chat.svg",
			ComposioSlug: "google_chat",
		},
		{
			ID:           "jira",
			Name:         "Jira",
			Category:     "Documentation",
			Status:       "ready",
			Detail:       "Link postmortem follow-up actions and recent deployment tickets cleanly",
			ConfigHint:   "ATLASSIAN_API_TOKEN + site URL",
			IconPath:     "/logos/jira.svg",
			ComposioSlug: "jira",
		},
		{
			ID:           "confluence",
			Name:         "Confluence",
			Category:     "Documentation",
			Status:       "ready",
			Detail:       "Index team runbooks alongside OKF Markdown entries for unified instant recall",
			ConfigHint:   "ATLASSIAN_API_TOKEN + space key",
			IconPath:     "/logos/confluence.svg",
			ComposioSlug: "confluence",
		},
		{
			ID:           "notion",
			Name:         "Notion",
			Category:     "Documentation",
			Status:       "ready",
			Detail:       "Export evidence-backed postmortems and sync SOP pages into Fulcrum memory",
			ConfigHint:   "NOTION_INTEGRATION_TOKEN",
			IconPath:     "/logos/notion.svg",
			ComposioSlug: "notion",
		},
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range connectors {
		if ov, ok := s.connState[connectors[i].ID]; ok {
			if ov.Connected {
				connectors[i].Status = "connected"
				connectors[i].ConnectedAt = ov.ConnectedAt
				if ov.AccountLabel != "" {
					connectors[i].AccountLabel = ov.AccountLabel
				}
				if ov.Endpoint != "" {
					connectors[i].Endpoint = ov.Endpoint
				}
			} else {
				connectors[i].Status = "ready"
				connectors[i].AccountLabel = ""
				connectors[i].ConnectedAt = ""
			}
		}
	}
	servers := make([]MCPServerView, 0, len(s.mcpConns))
	ids := make([]string, 0, len(s.mcpConns))
	for id := range s.mcpConns {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if ids[i] == "runlore-local" {
			return true
		}
		if ids[j] == "runlore-local" {
			return false
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		servers = append(servers, cloneMCPServerView(s.mcpConns[id].view))
	}
	return connectors, servers
}

// MCPConnectRequest registers an external Streamable-HTTP MCP server.
type MCPConnectRequest struct {
	Name        string            `json:"name"`
	URL         string            `json:"url"`
	BearerToken string            `json:"bearer_token,omitempty"`
	TokenEnv    string            `json:"token_env,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

// ConnectMCPServer handshakes with a Streamable-HTTP MCP server, lists its tools,
// and stores it so its tools can be clicked in the UI or wired into investigations.
func (s *Service) ConnectMCPServer(ctx context.Context, req MCPConnectRequest) (MCPServerView, error) {
	name := strings.TrimSpace(req.Name)
	rawURL := strings.TrimSpace(req.URL)
	if name == "" {
		name = "external-mcp"
	}
	if rawURL == "" {
		return MCPServerView{}, fmt.Errorf("MCP server URL is required")
	}
	apiKey := strings.TrimSpace(req.BearerToken)
	if apiKey == "" && strings.TrimSpace(req.TokenEnv) != "" {
		apiKey = strings.TrimSpace(os.Getenv(strings.TrimSpace(req.TokenEnv)))
	}

	id := slugify(name)
	if id == "runlore-local" {
		id = "ext-" + id
	}

	client := mcp.NewClient(id, rawURL, apiKey, req.Headers, s.log)
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if err := client.Initialize(cctx); err != nil {
		return MCPServerView{}, fmt.Errorf("initialize %s: %w", rawURL, err)
	}
	remote, err := client.ListTools(cctx)
	if err != nil {
		return MCPServerView{}, fmt.Errorf("list tools on %s: %w", rawURL, err)
	}

	tools := make([]MCPToolView, 0, len(remote))
	remoteMap := make(map[string]mcp.RemoteTool, len(remote))
	enabled := make(map[string]bool, len(remote))
	for _, rt := range remote {
		remoteMap[rt.Name] = rt
		enabled[rt.Name] = true
		tools = append(tools, MCPToolView{
			Name:        rt.Name,
			FullName:    id + "__" + rt.Name,
			Description: rt.Description,
			InputSchema: rt.InputSchema,
			Enabled:     true,
			SampleArgs:  sampleArgsFromSchema(rt.InputSchema),
		})
	}

	view := MCPServerView{
		ID:          id,
		Name:        name,
		Transport:   "streamable-http",
		URL:         rawURL,
		Status:      "connected",
		ConnectedAt: time.Now().UTC().Format(time.RFC3339),
		Tools:       tools,
	}

	s.mu.Lock()
	s.mcpConns[id] = &managedMCPServer{
		view:        view,
		client:      client,
		remoteTools: remoteMap,
		enabled:     enabled,
	}
	s.mu.Unlock()

	s.audit.Record("oncall-sre", "mcp_connect", rawURL, "connected", fmt.Sprintf("%s (%d tools)", id, len(tools)))
	s.emit("mcp_updated", "", view)
	return cloneMCPServerView(view), nil
}

// DisconnectMCPServer removes a user-added external MCP server.
func (s *Service) DisconnectMCPServer(id string) error {
	if id == "runlore-local" {
		return fmt.Errorf("cannot disconnect built-in runlore-local MCP server")
	}
	s.mu.Lock()
	_, ok := s.mcpConns[id]
	if ok {
		delete(s.mcpConns, id)
	}
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("MCP server %q not found", id)
	}
	s.audit.Record("oncall-sre", "mcp_disconnect", id, "removed", "Disconnected external MCP server")
	s.emit("mcp_updated", "", map[string]string{"removed": id})
	return nil
}

// ToggleMCPTool enables or disables an MCP tool for inclusion in Gemini investigations.
func (s *Service) ToggleMCPTool(serverID, toolName string, enabled bool) (MCPServerView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	srv, ok := s.mcpConns[serverID]
	if !ok {
		return MCPServerView{}, fmt.Errorf("MCP server %q not found", serverID)
	}
	if _, exists := srv.enabled[toolName]; !exists {
		return MCPServerView{}, fmt.Errorf("tool %q not found on %s", toolName, serverID)
	}
	srv.enabled[toolName] = enabled
	for i := range srv.view.Tools {
		if srv.view.Tools[i].Name == toolName {
			srv.view.Tools[i].Enabled = enabled
		}
	}
	return cloneMCPServerView(srv.view), nil
}

// CallMCPTool executes a clickable MCP tool call directly from the UI.
func (s *Service) CallMCPTool(ctx context.Context, serverID, toolName string, rawArgs json.RawMessage) (MCPCallResult, error) {
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}
	s.mu.RLock()
	srv, ok := s.mcpConns[serverID]
	var (
		localTool mcp.Tool
		hasLocal  bool
		client    *mcp.Client
	)
	if ok {
		localTool, hasLocal = srv.localTools[toolName]
		client = srv.client
	}
	s.mu.RUnlock()
	if !ok {
		return MCPCallResult{}, fmt.Errorf("MCP server %q not found", serverID)
	}

	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var (
		out string
		err error
	)
	if hasLocal {
		out, err = localTool.Handler(cctx, rawArgs)
	} else if client != nil {
		out, err = client.CallTool(cctx, toolName, rawArgs)
	} else {
		return MCPCallResult{}, fmt.Errorf("tool %q on %s has no handler", toolName, serverID)
	}

	res := MCPCallResult{
		ServerID:   serverID,
		Tool:       toolName,
		DurationMs: time.Since(start).Milliseconds(),
		Output:     redact.Secrets(out),
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}
	if err != nil {
		res.Error = redact.Secrets(err.Error())
	}
	return res, nil
}

// enabledExternalMCPTools returns investigate.Tool wrappers for all enabled external
// MCP tools so live Gemini investigations can invoke them automatically.
func (s *Service) enabledExternalMCPTools() []investigate.Tool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []investigate.Tool
	for id, srv := range s.mcpConns {
		if id == "runlore-local" || srv.client == nil {
			continue
		}
		for name, rt := range srv.remoteTools {
			if srv.enabled[name] {
				out = append(out, mcp.NewTool(srv.client, rt))
			}
		}
	}
	return out
}

// SetConnectorState records a workspace connector binding and logs it to the audit trail.
func (s *Service) SetConnectorState(req ConnectorConnectRequest) (ConnectorView, error) {
	id := strings.TrimSpace(req.ID)
	if id == "" {
		return ConnectorView{}, fmt.Errorf("connector id is required")
	}

	s.mu.Lock()
	if req.Connected {
		s.connState[id] = connectorOverride{
			Connected:    true,
			Endpoint:     strings.TrimSpace(req.Endpoint),
			AccountLabel: strings.TrimSpace(req.AccountLabel),
			ConnectedAt:  time.Now().UTC().Format(time.RFC3339),
		}
	} else {
		s.connState[id] = connectorOverride{Connected: false}
	}
	s.mu.Unlock()

	decision := "disconnected"
	if req.Connected {
		decision = "connected"
	}
	s.audit.Record("operator", "connector."+decision, id, decision, redact.Secrets(req.Endpoint))
	s.emit("mcp_updated", "", map[string]string{"connector": id, "status": decision})

	conns, _ := s.ListConnectors()
	for _, c := range conns {
		if c.ID == id {
			return c, nil
		}
	}
	return ConnectorView{}, fmt.Errorf("unknown connector %q", id)
}

func cloneMCPServerView(in MCPServerView) MCPServerView {
	cp := in
	cp.Tools = append([]MCPToolView(nil), in.Tools...)
	return cp
}

func sampleArgsForTool(name string) string {
	switch name {
	case "kb_search":
		return `{"query": "checkoutservice imagepullbackoff", "k": 5}`
	case "kb_get":
		return `{"path": "incidents/checkoutservice-rollout-failed-due-to-nonexistent-image.md"}`
	case "gitops_what_changed":
		return `{"namespace": "boutique"}`
	case "runlore_incidents":
		return `{"limit": 10}`
	default:
		return `{}`
	}
}

func sampleArgsFromSchema(raw json.RawMessage) string {
	if len(raw) == 0 {
		return `{}`
	}
	var s struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &s); err != nil || len(s.Properties) == 0 {
		return `{}`
	}
	sample := map[string]any{}
	keys := s.Required
	if len(keys) == 0 {
		for k := range s.Properties {
			keys = append(keys, k)
			if len(keys) >= 2 {
				break
			}
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch s.Properties[k].Type {
		case "integer", "number":
			sample[k] = 5
		case "boolean":
			sample[k] = true
		default:
			sample[k] = ""
		}
	}
	b, _ := json.MarshalIndent(sample, "", "  ")
	return string(b)
}
