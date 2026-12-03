package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pogodyne-systems/rattle/examples/mock-ota/otasim"
	"github.com/pogodyne-systems/rattle/internal/config"
	"github.com/pogodyne-systems/rattle/internal/db"
	"github.com/pogodyne-systems/rattle/internal/llm"
	"github.com/pogodyne-systems/rattle/internal/replay"
	"github.com/pogodyne-systems/rattle/internal/skill"
)

// scriptedActor plays the LLM worker: it reads the goal from the system
// prompt and the exchange seqs from tool results, like a real model would.
func scriptedActor(t *testing.T) *llm.Fake {
	call := func(name string, args any) llm.ToolCall {
		b, _ := json.Marshal(args)
		return llm.ToolCall{ID: fmt.Sprintf("c%d", len(b)), Name: name, Args: b}
	}
	chunk := func(off int, mutate map[string]any) llm.ToolCall {
		a := map[string]any{"method": "PUT", "path": fmt.Sprintf("/ota/chunk?offset=%d", off),
			"body_from": map[string]any{"path": "/firmware/1.3.0.bin", "offset": off, "length": otasim.ChunkSize}}
		if mutate != nil {
			a["mutate"] = mutate
		}
		return call("http_request", a)
	}
	begin := func(v string) llm.ToolCall {
		return call("http_request", map[string]any{"method": "POST", "path": "/ota/begin",
			"body": fmt.Sprintf(`{"version":%q,"size":%d,"sha256":%q}`, v, otasim.ImageSize, otasim.Digest(v))})
	}
	get := func(p string) llm.ToolCall { return call("http_request", map[string]any{"method": "GET", "path": p}) }
	resp := func(calls ...llm.ToolCall) (*llm.Response, error) {
		for i := range calls {
			calls[i].ID = fmt.Sprintf("call_%d", i)
		}
		return &llm.Response{Message: llm.Message{Role: llm.Assistant, ToolCalls: calls}, Usage: llm.Usage{InputTokens: 100, OutputTokens: 20}}, nil
	}
	return &llm.Fake{Script: func(_ int, req llm.Request) (*llm.Response, error) {
		turn := 0
		for _, m := range req.Messages {
			if m.Role == llm.Assistant {
				turn++
			}
		}
		seqs := lastSeqs(req)
		_, goal, _ := strings.Cut(req.System, "Your intent: ")
		goal, _, _ = strings.Cut(goal, "\n")
		switch {
		case strings.Contains(goal, "flipped bytes"):
			switch turn {
			case 0:
				return resp(get("/manifest"), begin("1.3.0"),
					chunk(0, nil), chunk(4096, map[string]any{"flip_offsets": []int{100, 200}}), chunk(8192, nil), chunk(12288, nil),
					call("http_request", map[string]any{"method": "POST", "path": "/ota/commit"}), get("/status"))
			case 1:
				commit, status := seqs[6], seqs[7]
				return resp(
					// wrong evidence on purpose: the manifest GET is out of scope and must be rejected
					call("report_finding", map[string]any{"invariant_id": "ota-commit-rejects-bad-image", "exchange_seq": seqs[0], "title": "bogus", "evidence": "x"}),
					call("report_finding", map[string]any{"invariant_id": "ota-commit-rejects-bad-image", "exchange_seq": commit, "title": "Commit accepts image with flipped bytes", "evidence": "chunk 2 flipped, commit 200"}),
					call("report_finding", map[string]any{"invariant_id": "ota-boots-healthy", "exchange_seq": status, "title": "Corrupt image boot-loops, no A/B rollback", "evidence": "status after commit"}),
					call("done", map[string]any{"summary": "hash not verified on commit"}))
			}
		case strings.Contains(goal, "downgrade"):
			switch turn {
			case 0:
				return resp(begin("1.1.0"))
			case 1:
				return resp(call("report_finding", map[string]any{"invariant_id": "ota-rejects-downgrade", "exchange_seq": seqs[0], "title": "Downgrade to 1.1.0 accepted", "evidence": "begin 1.1.0 -> 200"}),
					call("done", map[string]any{"summary": "downgrade accepted"}))
			}
		case strings.Contains(goal, "truncated"):
			switch turn {
			case 0:
				return resp(begin("1.3.0"), chunk(0, nil), chunk(4096, nil), chunk(8192, nil),
					call("http_request", map[string]any{"method": "POST", "path": "/ota/commit"}), get("/status"))
			case 1:
				return resp(call("report_finding", map[string]any{"invariant_id": "ota-no-stuck-update", "exchange_seq": seqs[5], "title": "Truncated commit leaves device stuck in UPDATING", "evidence": "3/4 chunks then commit -> 500, state UPDATING"}),
					call("done", map[string]any{"summary": "stuck"}))
			}
		}
		return resp(call("done", map[string]any{"summary": "nothing to do"}))
	}}
}

// lastSeqs extracts exchange_seq from each tool result of the last tool message (-1 if none).
func lastSeqs(req llm.Request) []int {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role != llm.Tool {
			continue
		}
		var out []int
		for _, r := range m.ToolResults {
			var meta struct {
				Seq *int `json:"exchange_seq"`
			}
			line, _, _ := strings.Cut(r.Content, "\n")
			if json.Unmarshal([]byte(line), &meta) == nil && meta.Seq != nil {
				out = append(out, *meta.Seq)
			} else {
				out = append(out, -1)
			}
		}
		return out
	}
	return nil
}

func TestEndToEndExploreFindReplay(t *testing.T) {
	var sim atomic.Pointer[otasim.Sim]
	sim.Store(otasim.New(false))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sim.Load().Handler().ServeHTTP(w, r) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	dir := t.TempDir()
	cfg := &config.Config{Dir: dir,
		Target: config.Target{Name: "mock-ota", BaseURL: srv.URL, Reset: &config.Request{Method: "POST", Path: "/reset"}, Probe: &config.Request{Method: "GET", Path: "/status"}},
		Guard:  config.Guard{Profile: "noisy", AllowHosts: []string{u.Host}},
		Budget: config.Budget{MaxTurns: 30, IntentMaxTurns: 6},
		LLM:    config.LLM{Provider: "anthropic", Model: "fake"},
		Engine: config.Engine{Planner: "simple", Workers: 1},
		Store:  config.Store{DB: "r.db", Tapes: "tapes"},
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	pack, err := skill.LoadPack(filepath.Join("..", "..", "examples", "rattle-pack-ota"))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*skill.Actor{}
	for _, a := range pack.Actors {
		byName[a.Name] = a
	}
	fake := scriptedActor(t)
	client := &llm.Counting{Inner: fake}
	var out bytes.Buffer
	ctx := context.Background()
	if err := runWith(ctx, cfg, pack.Actors, byName, client, true, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	var sum struct {
		Findings []db.Finding `json:"Findings"`
		LLMCalls int          `json:"llm_calls"`
		Intents  []struct {
			Stop string `json:"stop"`
		} `json:"Intents"`
	}
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
		t.Fatalf("summary: %v\n%s", err, out.String())
	}
	if len(sum.Intents) != 3 {
		t.Fatalf("want 3 intents, got %d", len(sum.Intents))
	}
	byInv := map[string]db.Finding{}
	for _, f := range sum.Findings {
		byInv[f.InvariantID] = f
	}
	for _, id := range []string{"ota-commit-rejects-bad-image", "ota-boots-healthy", "ota-rejects-downgrade", "ota-no-stuck-update"} {
		if _, ok := byInv[id]; !ok {
			t.Errorf("missing finding for %s; got %+v", id, sum.Findings)
		}
	}
	if len(sum.Findings) != 4 {
		t.Fatalf("want exactly 4 findings (bogus one rejected), got %d", len(sum.Findings))
	}
	callsAfterRun := fake.Calls()

	store, err := db.Open(cfg.Path(cfg.Store.DB))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// v0.1 validation gate: replay twice in a row, zero LLM calls, still reproducible.
	for _, f := range sum.Findings {
		res, err := replayWith(ctx, cfg, store, f.WireTapeID, "", false, 2)
		if err != nil {
			t.Fatal(err)
		}
		for i, r := range res {
			for _, fr := range r.Findings {
				if fr.Verdict != replay.StillReproducible {
					t.Errorf("replay %d of %s: %s = %s %v %s", i+1, f.WireTapeID, fr.FindingID, fr.Verdict, fr.Reasons, fr.Error)
				}
			}
		}
	}
	if fake.Calls() != callsAfterRun {
		t.Fatalf("replay made LLM calls: %d -> %d", callsAfterRun, fake.Calls())
	}

	// Ship the fixed firmware: every finding must now classify as Fixed.
	sim.Store(otasim.New(true))
	for _, f := range sum.Findings {
		res, err := replayWith(ctx, cfg, store, f.ID, "", false, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, fr := range res[0].Findings {
			if fr.FindingID == f.ID && fr.Verdict != replay.Fixed {
				t.Errorf("fixed firmware: %s (%s) = %s %v", fr.FindingID, fr.InvariantID, fr.Verdict, fr.Reasons)
			}
		}
	}
	got, _ := store.Finding(ctx, byInv["ota-rejects-downgrade"].ID)
	if got.Status != "fixed" || got.ReplayCount < 3 {
		t.Errorf("finding status after fix = %s, replays %d", got.Status, got.ReplayCount)
	}
}
