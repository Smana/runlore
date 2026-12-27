// SPDX-License-Identifier: Apache-2.0

package alertmanager

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Smana/runlore/internal/httpx"
)

func serveAlerts(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFiringMatchesTheWebhook(t *testing.T) {
	const labels = `"labels":{"alertname":"HighMem","severity":"critical","namespace":"prod","deployment":"web","env":"prod","cluster":"c1"}`
	const annotations = `"annotations":{"summary":"memory high","runbook_url":"https://runbooks.example/x"}`
	hook, err := (Source{}).Decode([]byte(`{"groupKey":"g1","alerts":[{"status":"firing",`+labels+`,`+annotations+
		`,"startsAt":"2026-12-27T10:00:00.5Z","fingerprint":"abc"}]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	// The API's shape: status is an object, and there is no group key.
	srv := serveAlerts(t, http.StatusOK, `[{`+labels+`,`+annotations+
		`,"startsAt":"2026-12-27T10:00:00.500Z","fingerprint":"abc","status":{"state":"active"},"receivers":[{"name":"runlore"}]}]`)
	got, err := Firing(context.Background(), srv.Client(), srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	want := hook.Requests[0]
	want.GroupKey = ""
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("API request differs from the webhook's:\n got %+v\nwant %+v", got, want)
	}
}

func TestFiringQuery(t *testing.T) {
	var path string
	var query map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query = r.URL.Path, r.URL.Query()
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	if _, err := Firing(context.Background(), srv.Client(), srv.URL+"/", "runlore"); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"active": {"true"}, "silenced": {"false"}, "inhibited": {"false"}, "receiver": {"^runlore$"}}
	if path != "/api/v2/alerts" || !reflect.DeepEqual(query, want) {
		t.Errorf("asked %s %v, want /api/v2/alerts %v", path, query, want)
	}

	if _, err := Firing(context.Background(), srv.Client(), srv.URL, "a.b|c"); err != nil {
		t.Fatal(err)
	}
	if got := query["receiver"]; len(got) != 1 || got[0] != `^a\.b\|c$` {
		t.Errorf("receiver = %v, want the name quoted for a regexp", got)
	}

	if _, err := Firing(context.Background(), srv.Client(), srv.URL, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := query["receiver"]; ok {
		t.Error("an empty receiver must not be sent")
	}
}

func TestFiringErrors(t *testing.T) {
	closed := serveAlerts(t, http.StatusOK, `[]`)
	closed.Close()
	cases := map[string]string{
		"500":               serveAlerts(t, http.StatusInternalServerError, `[]`).URL,
		"HTML":              serveAlerts(t, http.StatusOK, `<html>login</html>`).URL,
		"null":              serveAlerts(t, http.StatusOK, `null`).URL,
		"oversized":         serveAlerts(t, http.StatusOK, `[`+strings.Repeat(" ", maxBody)+`]`).URL,
		"closed connection": closed.URL,
	}
	for name, url := range cases {
		got, err := Firing(context.Background(), httpx.SecureClient(0), url, "")
		if err == nil || got != nil {
			t.Errorf("%s: got %v, %v; want an error and no list", name, got, err)
		}
	}
}

func TestFiringErrorsHideURLCredentials(t *testing.T) {
	closed := serveAlerts(t, http.StatusOK, `[]`)
	closed.Close()
	for _, url := range []string{
		strings.Replace(closed.URL, "http://", "http://bob:s3cret@", 1),
		"http://bob:s3cret@%zz",
		"http://bob:s3cret/x@host",
	} {
		_, err := Firing(context.Background(), httpx.SecureClient(0), url, "")
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error = %v, want one without the password", err)
		}
	}
}
