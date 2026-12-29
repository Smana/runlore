// SPDX-License-Identifier: Apache-2.0

package gitlab

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Smana/runlore/internal/providers"
)

const (
	address  = "jane.doe@example.com"
	mention  = "seen by " + address
	existing = "keep@example.org"
)

type sent struct {
	method, url string
	body        map[string]any
}

// mailForge answers just enough of the API for every write to run, and records the writes.
type mailForge struct {
	mu    sync.Mutex
	entry string // the entry on the merge request's branch
	bot   string // a repeat note already on the merge request
	sent  []sent
}

func (f *mailForge) client(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return New(srv.URL, "o/r", "main", func(context.Context) (string, error) { return "t", nil })
}

func (f *mailForge) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.Method != http.MethodGet {
		s := sent{method: r.Method, url: r.URL.String()}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &s.body)
		f.sent = append(f.sent, s)
		answer(map[string]any{"iid": 7, "web_url": "https://x.example/mr/7"})
		return
	}
	switch {
	case strings.HasSuffix(p, "/changes"):
		answer(map[string]any{"state": "opened", "labels": []string{"runlore"}, "source_branch": "runlore/kb-a-1",
			"source_project_id": 1, "target_project_id": 1, "changes_count": "1",
			"changes": []map[string]any{{"new_path": "incidents/a.md"}}})
	case strings.Contains(p, "/repository/files/"):
		answer(map[string]any{"encoding": "base64", "last_commit_id": "c", "content": base64.StdEncoding.EncodeToString([]byte(f.entry))})
	case strings.HasSuffix(p, "/user"):
		answer(map[string]any{"id": 1})
	case strings.HasSuffix(p, "/notes"):
		if f.bot == "" {
			answer([]any{})
			return
		}
		answer([]map[string]any{{"id": 3, "body": f.bot, "author": map[string]any{"id": 1}}})
	default:
		answer(map[string]any{})
	}
}

func texts(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, texts(e)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, e := range v {
			out = append(out, texts(e)...)
		}
		return out
	}
	return nil
}

// fill puts an address in every string a value holds, so a new field is covered.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(mention)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i))
			}
		}
	}
}

const plainEntry = "---\ntype: Incident\ntitle: A\n---\n\nbody\n"

var repeatSighting = providers.Repeat{At: time.Unix(0, 0), Resource: "user/" + address, Cause: "<" + address + ">"}

func addPersonLine(raw []byte) ([]byte, bool, error) {
	if strings.Contains(string(raw), "added: ") {
		return raw, false, nil
	}
	return append(slices.Clone(raw), []byte("added: "+mention+"\n")...), true, nil
}

// mailWrites is every write of this forge but CreateRevertDraftPR, with an address in each
// text it takes.
var mailWrites = map[string]func(context.Context, *Client) error{
	"OpenPR": func(ctx context.Context, c *Client) error {
		var e providers.KBEntry
		fill(reflect.ValueOf(&e).Elem())
		e.Type, e.Cause = "Incident", "<"+address+"> did it"
		_, err := c.OpenPR(ctx, e)
		return err
	},
	"CommentOnPR":    func(ctx context.Context, c *Client) error { return c.CommentOnPR(ctx, 1, mention) },
	"CommentOnIssue": func(ctx context.Context, c *Client) error { return c.CommentOnIssue(ctx, 1, mention) },
	"UpsertRepeatComment": func(ctx context.Context, c *Client) error {
		return c.UpsertRepeatComment(ctx, 1, repeatSighting)
	},
	"ReplaceLabel": func(ctx context.Context, c *Client) error { return c.ReplaceLabel(ctx, 1, mention, mention) },
	"AppendToEntryOnPR": func(ctx context.Context, c *Client) error {
		return c.AppendToEntryOnPR(ctx, 7, mention, "k")
	},
	"EditEntryOnPR": func(ctx context.Context, c *Client) error {
		_, err := c.EditEntryOnPR(ctx, 7, mention, addPersonLine)
		return err
	},
}

func TestForgeWritesHideEmails(t *testing.T) {
	for name, write := range mailWrites {
		t.Run(name, func(t *testing.T) {
			f := &mailForge{entry: plainEntry}
			if err := write(context.Background(), f.client(t)); err != nil {
				t.Fatal(err)
			}
			if len(f.sent) == 0 {
				t.Fatal("nothing was written")
			}
			for _, s := range f.sent {
				for _, text := range append(texts(s.body), s.url) {
					if strings.Contains(text, address) || strings.Contains(text, "jane-doe") {
						t.Errorf("%s %s sends the address: %q", s.method, s.url, text)
					}
					if strings.Contains(text, "runlore-") && strings.Contains(text, `\[`) {
						t.Errorf("%s %s broke a marker: %q", s.method, s.url, text)
					}
				}
			}
		})
	}
}

func TestEntryEditKeepsExistingText(t *testing.T) {
	for _, name := range []string{"AppendToEntryOnPR", "EditEntryOnPR"} {
		t.Run(name, func(t *testing.T) {
			f := &mailForge{entry: "---\ntype: Incident\ntitle: A\n---\n\nasked " + existing + "\n"}
			if err := mailWrites[name](context.Background(), f.client(t)); err != nil {
				t.Fatal(err)
			}
			written := strings.Join(texts(f.sent[0].body["actions"]), "\n")
			if !strings.Contains(written, "asked "+existing) || strings.Contains(written, address) {
				t.Errorf("written entry:\n%s", written)
			}
		})
	}
}

// The repeat note is read back: its state must still parse, and count a resource once.
func TestRepeatCommentStillReadsBack(t *testing.T) {
	f := &mailForge{}
	c := f.client(t)
	for range 2 {
		if err := c.UpsertRepeatComment(context.Background(), 1, repeatSighting); err != nil {
			t.Fatal(err)
		}
		f.bot, _ = f.sent[len(f.sent)-1].body["body"].(string)
	}
	state, ok := providers.ParseRepeatComment(f.bot)
	if !ok || state.Count != 2 || len(state.Resources) != 1 {
		t.Errorf("state %+v, ok %v, from:\n%s", state, ok, f.bot)
	}
}

// mailReads write nothing (WithLogger only configures; WebHost and CheckRevertFile ask
// nothing). CreateRevertBranch and CreateRevertDraftPR (revert.go) are left out of the table
// on purpose: a revert restores files byte for byte, and only its texts are masked, by
// request. TestRevertBodyHidesEmail in internal/executor/revertpr covers them.
var mailReads = []string{
	"BranchHead", "CheckRevertFile", "CommitDetail", "CreateRevertBranch", "CreateRevertDraftPR",
	"DefaultBranch", "FindOpenPRsByHead", "IsAncestor", "IsPROpen", "ListClosedUnmergedPRsByLabel",
	"ListDir", "ListIssuesByLabel", "ListPRsByLabel", "WebHost", "WithLogger",
}

func TestForgeWritesComplete(t *testing.T) {
	typ := reflect.TypeFor[*Client]()
	for i := range typ.NumMethod() {
		name := typ.Method(i).Name
		if _, ok := mailWrites[name]; !ok && !slices.Contains(mailReads, name) {
			t.Errorf("%s: add it to mailWrites, or to mailReads if it writes nothing", name)
		}
	}
}
