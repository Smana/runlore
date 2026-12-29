// SPDX-License-Identifier: Apache-2.0

package github

import (
	"cmp"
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

	"github.com/Smana/runlore/internal/catalog"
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
	files map[string]string // contents by path
	only  string            // when set, the files exist on every ref but this one
	pulls string            // the upkeep PR listing
	pr    string            // the body of the upkeep PR
	bot   string            // a repeat comment already on the PR
	sent  []sent
}

func (f *mailForge) client(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return New(srv.URL, "o", "r", "main", func(context.Context) (string, error) { return "t", nil })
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
		answer(map[string]any{"number": 7, "html_url": "https://x.example/pr/7"})
		return
	}
	_, file, isFile := strings.Cut(p, "/contents/")
	switch {
	case isFile:
		content, ok := f.files[file]
		if !ok || (f.only != "" && r.URL.Query().Get("ref") == f.only) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		answer(map[string]any{"sha": "s", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})
	case strings.Contains(p, "/git/ref/"):
		answer(map[string]any{"object": map[string]any{"sha": "h"}})
	case strings.HasSuffix(p, "/pulls"):
		_, _ = io.WriteString(w, cmp.Or(f.pulls, "[]"))
	case strings.HasSuffix(p, "/files"):
		answer([]map[string]any{{"filename": "incidents/a.md", "status": "added"}})
	case strings.HasSuffix(p, "/comments"):
		if f.bot == "" {
			answer([]any{})
			return
		}
		answer([]map[string]any{{"id": 3, "body": f.bot, "user": map[string]any{"type": "Bot"}}})
	case strings.Contains(p, "/pulls/"):
		answer(map[string]any{"state": "open", "body": f.pr, "mergeable": true,
			"head":   map[string]any{"ref": "runlore/kb-a-1", "sha": "h", "repo": map[string]any{"full_name": "o/r"}},
			"labels": []map[string]any{{"name": "runlore"}}})
	default:
		answer(map[string]any{})
	}
}

// texts is every string of a request, with file contents decoded.
func texts(key string, v any) []string {
	switch v := v.(type) {
	case string:
		if key == "content" {
			if raw, err := base64.StdEncoding.DecodeString(v); err == nil {
				v = string(raw)
			}
		}
		return []string{v}
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, texts(key, e)...)
		}
		return out
	case map[string]any:
		var out []string
		for k, e := range v {
			out = append(out, texts(k, e)...)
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
	"OpenIssue": func(ctx context.Context, c *Client) error {
		_, err := c.OpenIssue(ctx, providers.Investigation{Title: mention, Unresolved: []string{mention},
			RootCauses: []providers.Hypothesis{{Summary: mention}}})
		return err
	},
	"CreateIssue": func(ctx context.Context, c *Client) error {
		_, _, err := c.CreateIssue(ctx, mention, mention, []string{mention})
		return err
	},
	"EditIssue":      func(ctx context.Context, c *Client) error { return c.EditIssue(ctx, 1, mention) },
	"Comment":        func(ctx context.Context, c *Client) error { return c.Comment(ctx, 1, mention) },
	"CommentOnPR":    func(ctx context.Context, c *Client) error { return c.CommentOnPR(ctx, 1, mention) },
	"CommentOnIssue": func(ctx context.Context, c *Client) error { return c.CommentOnIssue(ctx, 1, mention) },
	"UpsertRepeatComment": func(ctx context.Context, c *Client) error {
		return c.UpsertRepeatComment(ctx, 1, repeatSighting)
	},
	"ReplaceLabel": func(ctx context.Context, c *Client) error { return c.ReplaceLabel(ctx, 1, "", mention) },
	"Close":        func(ctx context.Context, c *Client) error { return c.Close(ctx, 1) },
	"AppendToEntryOnPR": func(ctx context.Context, c *Client) error {
		return c.AppendToEntryOnPR(ctx, 7, mention, "k")
	},
	"EditEntryOnPR": func(ctx context.Context, c *Client) error {
		_, err := c.EditEntryOnPR(ctx, 7, mention, addPersonLine)
		return err
	},
	"OpenResolvePR": func(ctx context.Context, c *Client) error {
		_, err := c.OpenResolvePR(ctx, "incidents/a.md", addPersonLine, mention)
		return err
	},
	"OpenRetirePR": func(ctx context.Context, c *Client) error {
		_, err := c.OpenRetirePR(ctx, "incidents/a.md", mention)
		return err
	},
	"OpenRevalidatePR": func(ctx context.Context, c *Client) error {
		_, err := c.OpenRevalidatePR(ctx, "incidents/a.md", time.Now(), time.Hour, mention)
		return err
	},
	// Takes no text: the commit message comes from the entry it moves.
	"RebuildEntryPR": func(ctx context.Context, c *Client) error { return c.RebuildEntryPR(ctx, 7, "h") },
	"Upkeep.ProposeAffected": func(ctx context.Context, c *Client) error {
		u := &Upkeep{Client: c, Entries: func() []catalog.Entry {
			return []catalog.Entry{{Path: "incidents/a.md", Type: "Incident", Title: mention, Description: mention}}
		}}
		return u.ProposeAffected(ctx, "incidents/a.md", "apps/web")
	},
}

// mailFiles is the base: an entry, and the generated files the upkeep PR rebuilds.
func mailFiles() map[string]string {
	generated := "old " + existing + "\n<!-- runlore:generated:start -->\n<!-- runlore:generated:end -->\n"
	return map[string]string{"incidents/a.md": plainEntry, "index.md": generated, "log.md": generated}
}

func TestForgeWritesHideEmails(t *testing.T) {
	for name, write := range mailWrites {
		t.Run(name, func(t *testing.T) {
			f := &mailForge{files: mailFiles()}
			if name == "RebuildEntryPR" {
				// The entry is not on the base yet, and its title names a person.
				f.files["incidents/a.md"] = "---\ntype: Incident\ntitle: " + address + "\n---\n"
				f.only = "main"
			}
			c := f.client(t)
			if err := write(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			if len(f.sent) == 0 {
				t.Fatal("nothing was written")
			}
			for _, s := range f.sent {
				all := append(texts("", s.body), s.url)
				for _, text := range all {
					// The rebuilt entry keeps its bytes: it is not text RunLore adds.
					if name == "RebuildEntryPR" && strings.HasPrefix(text, "---\n") {
						continue
					}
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
	entry := "---\ntype: Incident\ntitle: A\n---\n\nasked " + existing + "\n"
	writes := map[string]func(context.Context, *Client) error{
		"AppendToEntryOnPR": mailWrites["AppendToEntryOnPR"],
		"EditEntryOnPR":     mailWrites["EditEntryOnPR"],
		"OpenResolvePR":     mailWrites["OpenResolvePR"],
		"OpenRetirePR":      mailWrites["OpenRetirePR"],
		"OpenRevalidatePR":  mailWrites["OpenRevalidatePR"],
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			f := &mailForge{files: map[string]string{"incidents/a.md": entry}}
			if err := write(context.Background(), f.client(t)); err != nil {
				t.Fatal(err)
			}
			var put string
			for _, s := range f.sent {
				if c, ok := s.body["content"]; ok {
					put = texts("content", c)[0]
				}
			}
			if !strings.Contains(put, "asked "+existing) || strings.Contains(put, address) {
				t.Errorf("written entry:\n%s", put)
			}
		})
	}
}

// The upkeep PR's description is edited in place: what a human wrote there stays.
func TestUpkeepKeepsExistingText(t *testing.T) {
	f := &mailForge{files: mailFiles(), pr: "ask " + existing,
		pulls: `[{"number":7,"state":"open","head":{"ref":"runlore/kb-upkeep","repo":{"full_name":"o/r"}},"labels":[{"name":"runlore"},{"name":"runlore-upkeep"}]}]`}
	u := &Upkeep{Client: f.client(t), Entries: func() []catalog.Entry {
		return []catalog.Entry{
			{Path: "incidents/a.md", Type: "Incident", Title: "a"},
			{Path: "incidents/b.md", Type: "Incident", Title: mention}, // listed again in index.md
		}
	}}
	if err := u.ProposeAffected(context.Background(), "incidents/a.md", "apps/web"); err != nil {
		t.Fatal(err)
	}
	var body string
	listed := 0
	for _, s := range f.sent {
		if b, ok := s.body["body"].(string); ok {
			body = b
		}
		if c, ok := s.body["content"]; ok {
			listed += strings.Count(texts("content", c)[0], "seen by [email]")
			if text := texts("content", c)[0]; strings.Contains(text, address) ||
				(strings.HasPrefix(text, "old ") && !strings.HasPrefix(text, "old "+existing)) {
				t.Errorf("written file:\n%s", text)
			}
		}
	}
	if listed == 0 {
		t.Error("no generated file was rebuilt with the masked title")
	}
	if !strings.HasPrefix(body, "ask "+existing+"\n") {
		t.Errorf("description = %q", body)
	}
}

// The repeat comment is read back: its state must still parse, and count a resource once.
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

// mailReads write nothing (WebHost and CheckRevertFile ask nothing). CreateRevertBranch and
// CreateRevertDraftPR (revert.go) are left out of the table on purpose: a revert restores
// blobs byte for byte, and only its texts are masked, by do. TestRevertBodyHidesEmail in
// internal/executor/revertpr covers them.
var mailReads = []string{
	"BranchHead", "CheckRevertFile", "CommitDetail", "CreateRevertBranch", "CreateRevertDraftPR",
	"DefaultBranch", "EntryPRState", "FindOpenPRsByHead", "IsAncestor", "IsPROpen",
	"ListClosedIssuesByLabel", "ListClosedUnmergedPRsByLabel", "ListDir", "ListIssueCommentBodies",
	"ListIssuesByLabel", "ListMergedPRsByLabel", "ListPRsByLabel", "ListTree", "PREntry", "PREntryText",
	"PullSummary", "WebHost",
}

func TestForgeWritesComplete(t *testing.T) {
	for prefix, typ := range map[string]reflect.Type{"": reflect.TypeFor[*Client](), "Upkeep.": reflect.TypeFor[*Upkeep]()} {
		for i := range typ.NumMethod() {
			name := prefix + typ.Method(i).Name
			if _, ok := mailWrites[name]; !ok && !slices.Contains(mailReads, name) {
				t.Errorf("%s: add it to mailWrites, or to mailReads if it writes nothing", name)
			}
		}
	}
}
