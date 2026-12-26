// SPDX-License-Identifier: Apache-2.0

package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

type glNote struct {
	ID        int64          `json:"id"`
	Body      string         `json:"body"`
	CreatedAt time.Time      `json:"created_at"`
	Author    map[string]int `json:"author"`
}

func TestUpsertRepeatComment(t *testing.T) {
	const self = 42
	const notes = "/api/v4/projects/o%2Fr/merge_requests/5/notes"
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	marked := func(id int64, author int, age time.Duration, count int) glNote {
		s := providers.RepeatState{Count: count, First: now.Add(-age), Resources: []string{"apps/a"}}
		return glNote{ID: id, Body: providers.RenderRepeatComment(s, providers.Repeat{}),
			CreatedAt: now.Add(-age), Author: map[string]int{"id": author}}
	}
	for name, tc := range map[string]struct {
		pages      [][]glNote
		listStatus int
		userStatus int
		wantEdit   int64
		wantPost   bool
		wantCount  int
		wantErr    bool
	}{
		"no repeat note yet":          {wantPost: true, wantCount: 1},
		"yesterday's note is edited":  {pages: [][]glNote{{marked(7, self, day, 1)}}, wantEdit: 7, wantCount: 2},
		"a 30-day-old note is edited": {pages: [][]glNote{{marked(7, self, 30*day, 3)}}, wantEdit: 7, wantCount: 4},
		"another author's marker is not trusted": {pages: [][]glNote{{marked(7, 9, day, 50)}},
			wantPost: true, wantCount: 1},
		"found on the second page": {pages: [][]glNote{{{ID: 1, Body: "lgtm"}}, {marked(7, self, day, 2)}},
			wantEdit: 7, wantCount: 3},
		"listing fails":           {listStatus: http.StatusForbidden, wantErr: true},
		"own identity unreadable": {userStatus: http.StatusForbidden, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			var edited int64
			var posted bool
			var written string
			userReads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct{ Body string }
				path := r.URL.EscapedPath()
				switch {
				case r.Method == http.MethodGet && path == "/api/v4/user":
					userReads++
					if tc.userStatus != 0 {
						w.WriteHeader(tc.userStatus)
						return
					}
					_, _ = fmt.Fprintf(w, `{"id":%d}`, self)
					return
				case r.Method == http.MethodGet && path == notes:
					if tc.listStatus != 0 {
						w.WriteHeader(tc.listStatus)
						return
					}
					page, _ := strconv.Atoi(r.URL.Query().Get("page"))
					next := ""
					if page < len(tc.pages) {
						next = strconv.Itoa(page + 1)
					}
					w.Header().Set("X-Next-Page", next)
					var out []glNote
					if page <= len(tc.pages) {
						out = tc.pages[page-1]
					}
					_ = json.NewEncoder(w).Encode(out)
					return
				case r.Method == http.MethodPost && path == notes:
					posted = true
				case r.Method == http.MethodPut:
					edited, _ = strconv.ParseInt(strings.TrimPrefix(path, notes+"/"), 10, 64)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, path)
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				written = in.Body
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			c := New(srv.URL, "o/r", "main", staticToken("tok"))
			repeat := providers.Repeat{At: now, Resource: "apps/b"}
			err := c.UpsertRepeatComment(context.Background(), 5, repeat)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if edited != tc.wantEdit || posted != tc.wantPost {
				t.Fatalf("edited=%d posted=%v, want %d/%v", edited, posted, tc.wantEdit, tc.wantPost)
			}
			if tc.wantErr {
				return
			}
			s, ok := providers.ParseRepeatComment(written)
			if !ok || s.Count != tc.wantCount || !slices.Contains(s.Resources, "apps/b") {
				t.Fatalf("state = %+v ok=%v, want count %d", s, ok, tc.wantCount)
			}
			// The token's own id is read once per client.
			if err := c.UpsertRepeatComment(context.Background(), 5, repeat); err != nil || userReads != 1 {
				t.Fatalf("second upsert: err=%v, GET /user read %d times, want 1", err, userReads)
			}
		})
	}
}
