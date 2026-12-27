package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gabrielassisxyz/kernl/internal/graph"
	"github.com/gabrielassisxyz/kernl/internal/graph/nodes"
	"github.com/gabrielassisxyz/kernl/internal/planning"
)

// TestParsePlanArgsLimit pins the --limit flag contract: the default stays 8,
// an explicit value is honoured, and a non-positive or non-numeric value is
// refused with an error that names the flag and the value - never silently
// falling back to the default, which would quietly measure the wrong depth.
func TestParsePlanArgsLimit(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantLimit int
		wantTopic string
		wantErr   string
	}{
		{name: "default", args: []string{"caching"}, wantLimit: 8, wantTopic: "caching"},
		{name: "explicit", args: []string{"--limit", "25", "caching"}, wantLimit: 25, wantTopic: "caching"},
		{name: "zero", args: []string{"--limit", "0", "caching"}, wantErr: `--limit must be positive, got 0`},
		{name: "negative", args: []string{"--limit", "-3", "caching"}, wantErr: `--limit must be positive, got -3`},
		{name: "non-numeric", args: []string{"--limit", "abc", "caching"}, wantErr: `--limit needs a positive integer, got "abc"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pa, err := parsePlanArgs(c.args)
			if c.wantErr != "" {
				if err == nil {
					t.Fatalf("parsePlanArgs(%v) = %+v, want error containing %q", c.args, pa, c.wantErr)
				}
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("parsePlanArgs(%v) error = %q, want it to contain %q", c.args, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parsePlanArgs(%v) unexpected error: %v", c.args, err)
			}
			if pa.limit != c.wantLimit {
				t.Errorf("parsePlanArgs(%v).limit = %d, want %d", c.args, pa.limit, c.wantLimit)
			}
			if pa.topic != c.wantTopic {
				t.Errorf("parsePlanArgs(%v).topic = %q, want %q", c.args, pa.topic, c.wantTopic)
			}
		})
	}
}

// TestParsePlanArgsExclude pins the --exclude flag contract. The refusal
// without --for-linking is checked in both positions relative to the other
// flags, because the answer must not depend on the order they are typed in.
func TestParsePlanArgsExclude(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantErrs []string
	}{
		{name: "before limit", args: []string{"--exclude", "note-1", "--limit", "9", "--for-linking", "caching"}},
		{name: "after limit", args: []string{"--for-linking", "--limit", "9", "--exclude", "note-1", "caching"}},
		{name: "without for-linking", args: []string{"--exclude", "note-1", "--limit", "9", "caching"},
			wantErrs: []string{"--exclude requires --for-linking"}},
		{name: "missing value at end", args: []string{"--for-linking", "caching", "--exclude"},
			wantErrs: []string{"--exclude requires a value", "--help"}},
		{name: "missing value before a flag", args: []string{"--for-linking", "--exclude", "--json", "caching"},
			wantErrs: []string{"--exclude requires a value", "--help"}},
		{name: "empty value", args: []string{"--for-linking", "--exclude", "", "caching"},
			wantErrs: []string{"--exclude requires a value", "--help"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pa, err := parsePlanArgs(c.args)
			if len(c.wantErrs) > 0 {
				if err == nil {
					t.Fatalf("parsePlanArgs(%q) = %+v, want error containing %q", c.args, pa, c.wantErrs)
				}
				for _, want := range c.wantErrs {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("parsePlanArgs(%q) error = %q, want it to contain %q", c.args, err, want)
					}
				}
				if code := exitCode(err); code != 2 {
					t.Errorf("parsePlanArgs(%q) exit code = %d, want 2 (usage)", c.args, code)
				}
				return
			}
			if err != nil {
				t.Fatalf("parsePlanArgs(%q) unexpected error: %v", c.args, err)
			}
			if pa.excludeID != "note-1" || pa.limit != 9 || pa.topic != "caching" {
				t.Errorf("parsePlanArgs(%q) = excludeID %q, limit %d, topic %q; want note-1, 9, caching",
					c.args, pa.excludeID, pa.limit, pa.topic)
			}
		})
	}
}

// TestPlanExcludeReachesTheLinkingRetrieval guards the hand-off the parse cases
// cannot see: an id that is parsed and then dropped would pass all of them.
func TestPlanExcludeReachesTheLinkingRetrieval(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfgPath := filepath.Join(dir, "kernl.yaml")
	cfg := `settings:
  agents:
    dummy:
      command: dummy
registry:
  repos:
    - path: ` + dir + `
      memoryManager: br
vault:
  root: ` + dir + `
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	excluded := seedPlanNotes(t, filepath.Join(dir, ".kernl-graph.db"), "Quicksilver Cache", "Quicksilver Tokens")[0]

	ids := func(args ...string) map[string]bool {
		out := captureStdout(t, func() error { return runPlan(cfgPath, append(args, "quicksilver")) })
		var got planOutput
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal %q: %v", out, err)
		}
		found := map[string]bool{}
		for _, n := range got.Notes {
			found[n.ID] = true
		}
		return found
	}
	if before := ids("--json", "--for-linking"); !before[excluded] || len(before) != 2 {
		t.Fatalf("without --exclude got %v, want both notes including %s", before, excluded)
	}
	if after := ids("--json", "--for-linking", "--exclude", excluded); after[excluded] || len(after) != 1 {
		t.Errorf("with --exclude %s got %v, want only the other note", excluded, after)
	}
}

// seedPlanNotes writes one note per title into a fresh graph database and
// returns their ids, closing the graph so the verb under test can open it.
func seedPlanNotes(t *testing.T, dbPath string, titles ...string) []string {
	t.Helper()
	ctx := context.Background()
	g, err := graph.Open(ctx, graph.Config{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	var ids []string
	err = g.DoWrite(ctx, func(tx *graph.WriteTx) error {
		for _, title := range titles {
			id, err := nodes.CreateNote(ctx, tx, nodes.Note{Title: title, Body: title}, nodes.Author{Name: "test"})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestPlanJSONClaimPathIsNull pins the null convention at the wire: a claim has
// no file on disk, so its path must serialize as an explicit JSON null, never
// as "" (which would be indistinguishable from "failed to resolve the path").
func TestPlanJSONClaimPathIsNull(t *testing.T) {
	out := newPlanOutput("deploy", []planning.ContextNote{
		{ID: "claim-1", Title: "Deploy cadence", Via: "claim", Snippet: "canary rollout"},
	})
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"path":null`) {
		t.Errorf("claim path must serialize as null, got: %s", raw)
	}
	if strings.Contains(string(raw), `"path":""`) {
		t.Errorf("claim path must not serialize as an empty string, got: %s", raw)
	}
}

// TestPlanJSONNoteCarriesIDAndPath verifies a content note's id and resolved
// path both land in the JSON, so the output can drive `kernl note read` with no
// extra lookup.
func TestPlanJSONNoteCarriesIDAndPath(t *testing.T) {
	p := "notes/caching.md"
	out := newPlanOutput("caching", []planning.ContextNote{
		{ID: "note-1", Title: "Caching", Via: "content", Snippet: "LRU", Path: &p},
	})
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"id":"note-1"`, `"path":"notes/caching.md"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("plan JSON missing %s, got: %s", want, raw)
		}
	}
}

// TestPlanJSONCarriesType verifies the node type lands in the JSON, so a
// consumer can tell a note from a task without guessing from a path.
func TestPlanJSONCarriesType(t *testing.T) {
	out := newPlanOutput("composer", []planning.ContextNote{
		{ID: "note-1", Title: "Caching", Via: "content", Type: "note", Snippet: "LRU"},
		{ID: "task-1", Title: "Report composer", Via: "content", Type: "task", Snippet: "markdown report"},
	})
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"type":"note"`, `"type":"task"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("plan JSON missing %s, got: %s", want, raw)
		}
	}
}
