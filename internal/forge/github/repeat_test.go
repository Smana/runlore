// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

type ghComment struct {
	ID        int64             `json:"id"`
	Body      string            `json:"body"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
	User      map[string]string `json:"user"`
}

func TestUpsertRepeatComment(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	marked := func(id int64, userType string, age time.Duration, count int) ghComment {
		s := providers.RepeatState{Count: count, First: now.Add(-age), Resources: []string{"apps/a"}}
		return ghComment{ID: id, Body: providers.RenderRepeatComment(s, providers.Repeat{}),
			CreatedAt: now.Add(-age), UpdatedAt: now.Add(-age), User: map[string]string{"type": userType}}
	}
	// A full first page of other people's comments.
	var full []ghComment
	for i := range 100 {
		full = append(full, ghComment{ID: int64(1000 + i), Body: "lgtm", User: map[string]string{"type": "User"}})
	}
	for name, tc := range map[string]struct {
		comments   []ghComment
		listStatus int
		wantEdit   int64 // 0: no edit
		wantPost   bool
		wantCount  int
		wantRes    []string
		wantErr    bool
	}{
		"no repeat comment yet": {wantPost: true, wantCount: 1, wantRes: []string{"apps/b"}},
		"yesterday's comment is edited": {comments: []ghComment{marked(7, "Bot", day, 1)},
			wantEdit: 7, wantCount: 2, wantRes: []string{"apps/a", "apps/b"}},
		"a 30-day-old comment is edited": {comments: []ghComment{marked(7, "Bot", 30*day, 3)},
			wantEdit: 7, wantCount: 4, wantRes: []string{"apps/a", "apps/b"}},
		"a human's marker is not trusted": {comments: []ghComment{marked(7, "User", day, 50)},
			wantPost: true, wantCount: 1, wantRes: []string{"apps/b"}},
		"found on the second page": {comments: append(slices.Clone(full), marked(7, "Bot", day, 2)),
			wantEdit: 7, wantCount: 3, wantRes: []string{"apps/a", "apps/b"}},
		"listing fails": {listStatus: http.StatusInternalServerError, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			var edited int64
			var posted bool
			var written string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct{ Body string }
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/5/comments":
					if tc.listStatus != 0 {
						w.WriteHeader(tc.listStatus)
						return
					}
					page, _ := strconv.Atoi(r.URL.Query().Get("page"))
					from := min((page-1)*100, len(tc.comments))
					_ = json.NewEncoder(w).Encode(tc.comments[from:min(from+100, len(tc.comments))])
					return
				case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/5/comments":
					posted = true
				case r.Method == http.MethodPatch:
					if _, err := fmt.Sscanf(r.URL.Path, "/repos/o/r/issues/comments/%d", &edited); err != nil {
						t.Errorf("unexpected edit path %s", r.URL.Path)
					}
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				_ = json.NewDecoder(r.Body).Decode(&in)
				written = in.Body
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			c := New(srv.URL, "o", "r", "main", staticToken("tok"))
			err := c.UpsertRepeatComment(context.Background(), 5, providers.Repeat{At: now, Resource: "apps/b"})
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
			if !ok || s.Count != tc.wantCount || !slices.Equal(s.Resources, tc.wantRes) {
				t.Fatalf("state = %+v ok=%v, want count %d resources %v", s, ok, tc.wantCount, tc.wantRes)
			}
		})
	}
}
