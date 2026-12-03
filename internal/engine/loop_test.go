package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/pogodyne-systems/rattle/internal/actor"
	"github.com/pogodyne-systems/rattle/internal/budget"
	"github.com/pogodyne-systems/rattle/internal/config"
	"github.com/pogodyne-systems/rattle/internal/db"
	"github.com/pogodyne-systems/rattle/internal/guard"
	"github.com/pogodyne-systems/rattle/internal/invariant"
	"github.com/pogodyne-systems/rattle/internal/llm"
	"github.com/pogodyne-systems/rattle/internal/skill"
	"github.com/pogodyne-systems/rattle/internal/wire"
)

func setup(t *testing.T, maxTurns int, client llm.Client) (*Engine, *db.Store) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	store, err := db.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	store.StartRun(ctx, "run", "{}")
	a := &skill.Actor{Name: "probe", Description: "d", Goals: []string{"g1", "g2", "g3", "g4"},
		Invariants: []invariant.Invariant{{ID: "ok", Check: invariant.Check{StatusIn: []int{200}}}}}
	task := budget.NewTask(maxTurns, 0, 0.25)
	w := &actor.Worker{Store: store, LLM: client, Guard: guard.New(config.Guard{Profile: "quiet", AllowHosts: []string{u.Host}, AllowMethods: []string{"GET"}, AllowPathPrefix: []string{"/"}}),
		Adapter: wire.NewHTTPAdapter(5 * time.Second), Task: task, Boundary: actor.NewBoundary(),
		Target: config.Target{Name: "t", BaseURL: srv.URL}, Budget: config.Budget{IntentMaxTurns: 3},
		TapesDir: t.TempDir(), RunID: "run", Actors: map[string]*skill.Actor{"probe": a}}
	if err := w.SetupGraph(ctx); err != nil {
		t.Fatal(err)
	}
	return &Engine{Store: store, Planner: &actor.SimplePlanner{}, Worker: w, Task: task, Workers: 2, RunID: "run",
		Target: "t", Actors: []*skill.Actor{a}, Tick: 5 * time.Millisecond}, store
}

func probeThenDone() *llm.Fake {
	return &llm.Fake{Script: func(_ int, req llm.Request) (*llm.Response, error) {
		name, args := "http_request", map[string]any{"method": "GET", "path": "/x"}
		if len(req.Messages) > 1 {
			name, args = "done", map[string]any{"summary": "ok"}
		}
		b, _ := json.Marshal(args)
		return &llm.Response{Message: llm.Message{Role: llm.Assistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: name, Args: b}}}, Usage: llm.Usage{InputTokens: 1}}, nil
	}}
}

func TestEngineRunsAllGoalsConcurrently(t *testing.T) {
	e, store := setup(t, 100, probeThenDone())
	sum, err := e.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Intents) != 4 || sum.StopReason != "planner_finished" {
		t.Fatalf("summary = %+v", sum)
	}
	for _, r := range sum.Intents {
		if r.Stop != "done" || r.TapeID == "" {
			t.Fatalf("intent = %+v", r)
		}
	}
	if sum.QuietSkips == 0 {
		t.Error("expected quiet-mode skips while both workers were busy")
	}
	cov, _ := store.Coverage(context.Background())
	if len(cov) != 3 { // product, interface, GET /x
		t.Fatalf("coverage = %+v", cov)
	}
}

func TestEngineStopsAtBudget(t *testing.T) {
	e, _ := setup(t, 4, probeThenDone()) // reserve 25% → wrap-up after 3 turns
	sum, err := e.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sum.Usage.Turns > 4 {
		t.Fatalf("hard cap exceeded: %+v", sum.Usage)
	}
	if len(sum.Intents) >= 4 {
		t.Fatalf("wrap-up should have stopped new intents: %d ran", len(sum.Intents))
	}
}
