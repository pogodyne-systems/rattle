// Package actor holds the Planner and Worker roles: the Planner turns graph
// state into tightly scoped Intents; a Worker executes one Intent with its
// Actor's SKILL.md playbook, recording every byte on a wire tape.
package actor

import (
	"context"

	"github.com/pogodyne-systems/rattle/internal/budget"
	"github.com/pogodyne-systems/rattle/internal/db"
	"github.com/pogodyne-systems/rattle/internal/skill"
)

// Intent is one dispatched unit of exploration.
type Intent struct {
	ID       int64  `json:"id"` // exploration node id
	Actor    string `json:"actor"`
	Goal     string `json:"goal"`
	MaxTurns int    `json:"max_turns"`
}

// Result is what a Worker reports back.
type Result struct {
	Intent   Intent   `json:"intent"`
	Summary  string   `json:"summary"`
	TapeID   string   `json:"tape_id"`
	Findings []string `json:"findings"`
	Turns    int      `json:"turns"`
	Tokens   int      `json:"tokens"`
	Stop     string   `json:"stop"` // done | budget | no_tool_call | error | canceled
	Err      string   `json:"error,omitempty"`
}

// TodoItem is one entry of the Planner's durable todolist.
type TodoItem struct {
	ID     int    `json:"id"`
	Text   string `json:"text"`
	Status string `json:"status"` // pending | in_progress | done | dropped
}

// Dispatch asks the engine to start an Intent.
type Dispatch struct {
	Actor    string `json:"actor"`
	Goal     string `json:"goal"`
	MaxTurns int    `json:"max_turns,omitempty"`
}

// Decision is a Planner's output for one wake-up.
type Decision struct {
	Todo     []TodoItem `json:"todo"`
	Dispatch []Dispatch `json:"dispatch"`
	Finish   bool       `json:"finish"`
	Reason   string     `json:"reason"`
}

// State is what a Planner sees.
type State struct {
	RunID       string
	Target      string
	Actors      []*skill.Actor
	Todo        []TodoItem
	InFlight    []Intent
	Completed   []Result
	Findings    []db.Finding
	Coverage    []db.SystemNode
	Usage       budget.Usage
	WrapUp      bool
	FreeWorkers int
}

// Planner decides what to explore next.
type Planner interface {
	Plan(ctx context.Context, s State) (Decision, error)
}
