// SPDX-License-Identifier: Apache-2.0

package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Smana/runlore/internal/providers"
)

// A directory longer than a page must be read to its end, with or without the cursor header.
func TestListDirReadsEveryPage(t *testing.T) {
	for _, cursor := range []bool{true, false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			n := 100
			if page == 3 {
				n = 7
			}
			if cursor {
				next := ""
				if page < 3 {
					next = strconv.Itoa(page + 1)
				}
				w.Header().Set("X-Next-Page", next)
			}
			entries := make([]map[string]string, n)
			for i := range entries {
				entries[i] = map[string]string{"id": "1", "name": fmt.Sprintf("p%d-%d", page, i), "type": "blob", "mode": "100644"}
			}
			_ = json.NewEncoder(w).Encode(entries)
		}))
		c := New(srv.URL, "", "", func(context.Context) (string, error) { return "tok", nil })
		got, err := c.ListDir(context.Background(), "org/gitops", providers.TreeDir{Commit: "abc"})
		if err != nil || len(got) != 207 {
			t.Errorf("cursor=%v: %d entries, err %v; want 207", cursor, len(got), err)
		}
		srv.Close()
	}
}

// A fork's merge request from a branch of the same name is not RunLore's.
func TestFindOpenPRsByHeadIgnoresForks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"web_url":"https://x/1","iid":1,"source_project_id":9,"target_project_id":3}]`))
	}))
	defer srv.Close()
	c := New(srv.URL, "", "", func(context.Context) (string, error) { return "tok", nil })
	found, err := c.FindOpenPRsByHead(context.Background(), "org/gitops", "runlore/revert-abc")
	if err != nil || len(found) > 0 {
		t.Fatalf("found=%v err=%v, want the fork ignored", found, err)
	}
}
