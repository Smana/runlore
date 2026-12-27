// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/source"
	"gopkg.in/yaml.v3"
)

const (
	replicaWebhookToken  = "fake-webhook-token"
	replicaApprovalToken = "fake-approval-token"
)

type nopPauser struct{}

func (*nopPauser) Pause()       {}
func (*nopPauser) Resume()      {}
func (*nopPauser) Paused() bool { return false }

// replica builds a full Server with an authenticated alertmanager webhook.
func replica(t *testing.T, fwd *Forward) *Server {
	t.Helper()
	cfg := &config.Config{}
	cfg.Sources = map[string]yaml.Node{"alertmanager": {}}
	built, err := source.BuildEnabled(source.Deps{Cfg: cfg, Raw: cfg.Sources})
	if err != nil {
		t.Fatalf("build sources: %v", err)
	}
	pipe := source.NewPipeline(cfg, &spyEnqueuer{}, nil, discardLog)
	acts := Actions{WebhookToken: replicaWebhookToken, Token: replicaApprovalToken, Pauser: &nopPauser{}}
	return New(nil, acts, built, pipe, nil, fwd, discardLog)
}

// replicaPair is a real leader on a real socket and a follower that proxies to it.
func replicaPair(t *testing.T, leaderSecrets, followerSecrets []string) (leader, follow *Server) {
	t.Helper()
	leader = replica(t, &Forward{IsLeader: func() bool { return true }, Secrets: leaderSecrets, Log: discardLog})
	srv := httptest.NewServer(leader.Handler())
	t.Cleanup(srv.Close)
	fwd := follower(func() string { return srv.Listener.Addr().String() })
	fwd.Secrets = followerSecrets
	return leader, replica(t, fwd)
}

// post sends one alert from client with token and returns the status.
func post(s *Server, client, token string, header http.Header) int {
	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(alertBody))
	req.RemoteAddr = client + ":40000"
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr.Code
}

func secrets() []string { return []string{replicaWebhookToken, replicaApprovalToken, ""} }

func TestBadClientDoesNotBlockOthers(t *testing.T) {
	_, follow := replicaPair(t, secrets(), secrets())
	for range 20 {
		post(follow, "10.1.1.1", "wrong", nil)
	}
	if code := post(follow, "10.2.2.2", replicaWebhookToken, nil); code != http.StatusAccepted {
		t.Fatalf("another client's right token = %d, want 202", code)
	}
}

// The action endpoints share the guard, with their own token and header.
func TestBadApproverDoesNotBlockOthers(t *testing.T) {
	_, follow := replicaPair(t, secrets(), secrets())
	pause := func(client, token string) int {
		req := httptest.NewRequest(http.MethodPost, "/actions/pause", nil)
		req.RemoteAddr = client + ":40000"
		req.Header.Set("X-Approval-Token", token)
		rr := httptest.NewRecorder()
		follow.Handler().ServeHTTP(rr, req)
		return rr.Code
	}
	for range 20 {
		pause("10.1.1.1", "wrong")
	}
	if code := pause("10.2.2.2", replicaApprovalToken); code != http.StatusOK {
		t.Fatalf("another client's right token = %d, want 200", code)
	}
	if code := pause("10.1.1.1", replicaApprovalToken); code != http.StatusForbidden {
		t.Fatalf("blocked client = %d, want 403", code)
	}
}

func TestBadClientStillBlocked(t *testing.T) {
	_, follow := replicaPair(t, secrets(), secrets())
	for range 20 {
		post(follow, "10.1.1.1", "wrong", nil)
	}
	if code := post(follow, "10.1.1.1", replicaWebhookToken, nil); code != http.StatusUnauthorized {
		t.Fatalf("blocked client through the follower = %d, want 401", code)
	}
}

// claim builds the headers a client would send to pose as addr, signed with the
// key derived from secrets at the given time.
func claim(addr string, at time.Time, secrets ...string) http.Header {
	h := http.Header{}
	h.Set(clientHeader, addr)
	ts := strconv.FormatInt(at.Unix(), 10)
	proof := ts + ":00"
	if key := proofKey(secrets); key != nil {
		proof = ts + ":" + clientMAC(key, ts, addr)
	}
	h.Set(clientProofHeader, proof)
	return h
}

func TestForgedClientHeader(t *testing.T) {
	cases := map[string]func(addr string) http.Header{
		"no key":        func(a string) http.Header { return claim(a, time.Now()) },
		"wrong key":     func(a string) http.Header { return claim(a, time.Now(), "guess") },
		"webhook token": func(a string) http.Header { return claim(a, time.Now(), replicaWebhookToken) },
		"stale proof":   func(a string) http.Header { return claim(a, time.Now().Add(-time.Hour), secrets()...) },
		"future proof":  func(a string) http.Header { return claim(a, time.Now().Add(time.Hour), secrets()...) },
		"moved to other": func(a string) http.Header {
			h := claim("10.9.9.9", time.Now(), secrets()...)
			h.Set(clientHeader, a)
			return h
		},
	}
	for name, header := range cases {
		for _, via := range []string{"leader", "follower"} {
			t.Run(name+" to "+via, func(t *testing.T) {
				leader, follow := replicaPair(t, secrets(), secrets())
				target := leader
				if via == "follower" {
					target = follow
				}
				for i := range 20 {
					post(target, "10.3.3.3", "wrong", header(fmt.Sprintf("10.4.0.%d", i)))
				}
				if code := post(target, "10.3.3.3", replicaWebhookToken, header("10.4.1.1")); code != http.StatusUnauthorized {
					t.Fatalf("forging client = %d, want 401: blocked by its own address", code)
				}
			})
		}
	}
}

// Without a usable proof the sender's own address counts, as before: a mixed
// version rollout, or replicas whose secrets differ, keep working.
func TestUnprovenClientCountsAgainstTheSender(t *testing.T) {
	cases := map[string]struct{ leader, follower []string }{
		"no secret":         {nil, []string{"", ""}},
		"old follower":      {secrets(), nil},
		"rotated on leader": {[]string{"new"}, secrets()},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, follow := replicaPair(t, c.leader, c.follower)
			if code := post(follow, "10.1.1.1", replicaWebhookToken, nil); code != http.StatusAccepted {
				t.Fatalf("right token = %d, want 202", code)
			}
			for range 20 {
				post(follow, "10.1.1.1", "wrong", nil)
			}
			if code := post(follow, "10.2.2.2", replicaWebhookToken, nil); code != http.StatusUnauthorized {
				t.Fatalf("second client = %d, want 401: both count as the follower", code)
			}
		})
	}
}

func TestLostLeadIsRetried(t *testing.T) {
	third := newFakeLeader(t)
	stale := replica(t, follower(third.addr)) // lost the lead, and knows the next holder
	srv := httptest.NewServer(stale.Handler())
	t.Cleanup(srv.Close)
	first := replica(t, follower(func() string { return srv.Listener.Addr().String() }))

	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(alertBody))
	rr := httptest.NewRecorder()
	first.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("lost lead = %d (Retry-After %q), want 503 with Retry-After", rr.Code, rr.Header().Get("Retry-After"))
	}
	if n := len(third.requests()); n != 0 {
		t.Fatalf("request hopped a second time (%d)", n)
	}
}
