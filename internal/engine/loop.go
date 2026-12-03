// Package engine runs the event-driven exploration loop: one planner loop
// that wakes on worker results and graph changes, and N worker goroutines
// that each execute one Intent at a time.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/pogodyne-systems/rattle/internal/actor"
	"github.com/pogodyne-systems/rattle/internal/budget"
	"github.com/pogodyne-systems/rattle/internal/db"
	"github.com/pogodyne-systems/rattle/internal/skill"
)

// Engine wires a Planner to a pool of Workers.
type Engine struct {
	Store   *db.Store
	Planner actor.Planner
	Worker  *actor.Worker
	Task    *budget.Task
	Workers int
	RunID   string
	Target  string
	Actors  []*skill.Actor
	Tick    time.Duration // how often to look at the graph while workers are busy
	Logf    func(format string, a ...any)
	MaxIdle int // consecutive planner wakes with nothing dispatched and nothing in flight before stopping
}

// Summary reports what a run did.
type Summary struct {
	RunID        string         `json:"run_id"`
	Intents      []actor.Result `json:"intents"`
	Findings     []db.Finding   `json:"findings"`
	Usage        budget.Usage   `json:"usage"`
	PlannerWakes int            `json:"planner_wakes"`
	QuietSkips   int            `json:"quiet_skips"`
	StopReason   string         `json:"stop_reason"`
}

func (e *Engine) logf(format string, a ...any) {
	if e.Logf != nil {
		e.Logf(format, a...)
	}
}

// Run explores until the planner finishes, the budget runs out or ctx ends.
func (e *Engine) Run(ctx context.Context) (Summary, error) {
	if e.Workers < 1 {
		e.Workers = 1
	}
	if e.Tick == 0 {
		e.Tick = 2 * time.Second
	}
	if e.MaxIdle == 0 {
		e.MaxIdle = 2
	}
	sum := Summary{RunID: e.RunID}
	names := map[string]*skill.Actor{}
	for _, a := range e.Actors {
		names[a.Name] = a
	}
	goalID, err := e.Store.AddExploration(ctx, db.ExplorationNode{RunID: e.RunID, Kind: "goal",
		Title: fmt.Sprintf("Explore %s with %d actor(s)", e.Target, len(e.Actors)), Status: "running"})
	if err != nil {
		return sum, err
	}

	intents := make(chan actor.Intent)
	results := make(chan actor.Result, e.Workers)
	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()
	for i := 0; i < e.Workers; i++ {
		go func() {
			for in := range intents {
				results <- e.Worker.Run(workerCtx, in)
			}
		}()
	}

	inflight := map[int64]actor.Intent{}
	var todo []actor.TodoItem
	lastFP := ""
	idle := 0
	ticker := time.NewTicker(e.Tick)
	defer ticker.Stop()

	handle := func(r actor.Result) {
		delete(inflight, r.Intent.ID)
		sum.Intents = append(sum.Intents, r)
		status := r.Stop
		body := r.Summary
		if r.Err != "" {
			body = "error: " + r.Err + "\n" + body
		}
		if err := e.Store.UpdateExploration(context.WithoutCancel(ctx), r.Intent.ID, status, body); err != nil {
			e.logf("update intent: %v", err)
		}
		e.logf("intent #%d %s finished: %s (%d turns, %d findings) tape %s", r.Intent.ID, r.Intent.Actor, r.Stop, r.Turns, len(r.Findings), r.TapeID)
	}

	// wait blocks until a worker result, a tick, or cancellation. It returns false on cancellation.
	wait := func() bool {
		select {
		case r := <-results:
			handle(r)
		case <-ticker.C:
		case <-ctx.Done():
			return false
		}
		return true
	}

loop:
	for {
		if ctx.Err() != nil {
			sum.StopReason = "canceled"
			break
		}
		free := e.Workers - len(inflight)
		fp, err := e.Store.Fingerprint(ctx, e.RunID)
		if err != nil {
			return sum, err
		}
		// Quiet mode: while workers are busy, skip planning if the graph has not
		// changed or there is no free worker to act on a new plan.
		if len(inflight) > 0 && (fp == lastFP || free == 0) {
			sum.QuietSkips++
			if !wait() {
				sum.StopReason = "canceled"
				break
			}
			continue
		}
		if e.Task.Exhausted() || (e.Task.InWrapUp() && len(inflight) == 0 && sum.PlannerWakes > 0) {
			if len(inflight) == 0 {
				sum.StopReason = "budget"
				break
			}
			if !wait() {
				sum.StopReason = "canceled"
				break
			}
			continue
		}

		state := actor.State{RunID: e.RunID, Target: e.Target, Actors: e.Actors, Todo: todo,
			Completed: sum.Intents, Usage: e.Task.Usage(), WrapUp: e.Task.InWrapUp(), FreeWorkers: free}
		for _, in := range inflight {
			state.InFlight = append(state.InFlight, in)
		}
		if state.Findings, err = e.Store.Findings(ctx, e.RunID, ""); err != nil {
			return sum, err
		}
		if state.Coverage, err = e.Store.Coverage(ctx); err != nil {
			return sum, err
		}
		sum.PlannerWakes++
		dec, err := e.Planner.Plan(ctx, state)
		lastFP = fp
		if err != nil {
			e.logf("planner: %v", err)
			if len(inflight) == 0 {
				sum.StopReason = "planner_error"
				sum.Usage = e.Task.Usage()
				return sum, err
			}
			if !wait() {
				sum.StopReason = "canceled"
				break
			}
			continue
		}
		if dec.Todo != nil {
			todo = dec.Todo
			if b, err := json.Marshal(todo); err == nil {
				_ = e.Store.SetTodo(ctx, e.RunID, string(b))
			}
		}
		dispatched := 0
		for _, d := range dec.Dispatch {
			if e.Workers-len(inflight) <= 0 || !e.Task.CanStartIntent() {
				break
			}
			if _, ok := names[d.Actor]; !ok {
				e.logf("planner dispatched unknown actor %q; skipped", d.Actor)
				continue
			}
			id, err := e.Store.AddExploration(ctx, db.ExplorationNode{RunID: e.RunID, Kind: "intent", ParentID: goalID, Actor: d.Actor, Title: d.Goal, Status: "running"})
			if err != nil {
				return sum, err
			}
			in := actor.Intent{ID: id, Actor: d.Actor, Goal: d.Goal, MaxTurns: d.MaxTurns}
			select {
			case intents <- in:
			case <-ctx.Done():
				break loop
			}
			inflight[id] = in
			dispatched++
			e.logf("dispatch intent #%d → %s: %s", id, d.Actor, d.Goal)
		}
		if dec.Finish && len(inflight) == 0 {
			sum.StopReason = "planner_finished"
			break
		}
		if dispatched == 0 && len(inflight) == 0 {
			idle++
			if idle >= e.MaxIdle {
				sum.StopReason = "planner_idle"
				break
			}
			continue
		}
		idle = 0
		if len(inflight) > 0 && !wait() {
			sum.StopReason = "canceled"
			break
		}
	}

	close(intents)
	if sum.StopReason == "canceled" {
		cancelWorkers()
	}
	for len(inflight) > 0 {
		handle(<-results)
	}
	final := "done"
	if sum.StopReason == "canceled" {
		final = "canceled"
	}
	_ = e.Store.UpdateExploration(context.WithoutCancel(ctx), goalID, final, sum.StopReason)
	sum.Usage = e.Task.Usage()
	var err2 error
	sum.Findings, err2 = e.Store.Findings(context.WithoutCancel(ctx), e.RunID, "")
	return sum, err2
}
