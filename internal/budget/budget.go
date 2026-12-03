// Package budget enforces hard turn/token caps for a task and its intents.
//
// A Task tracker owns the run-wide caps and a wrap-up reserve: once the
// remaining budget falls inside the reserve, no new intents may start and
// running intents are told to wrap up. Intent trackers carry their own caps
// and charge every spend to their parent task.
package budget

import (
	"errors"
	"fmt"
	"sync"
)

// ErrExhausted is returned when a spend would exceed a hard cap.
var ErrExhausted = errors.New("budget exhausted")

// Usage is a snapshot of spend against caps.
type Usage struct {
	Turns, MaxTurns   int
	Tokens, MaxTokens int
}

func (u Usage) String() string {
	return fmt.Sprintf("turns %d/%d, tokens %d/%d", u.Turns, u.MaxTurns, u.Tokens, u.MaxTokens)
}

// Task is the run-wide tracker. Safe for concurrent use.
type Task struct {
	mu        sync.Mutex
	maxTurns  int
	maxTokens int
	reserve   float64
	turns     int
	tokens    int
}

// NewTask builds a task tracker. reserve is the fraction (0..1) of both caps held for wrap-up.
func NewTask(maxTurns, maxTokens int, reserve float64) *Task {
	return &Task{maxTurns: maxTurns, maxTokens: maxTokens, reserve: reserve}
}

// Spend charges one LLM turn and its tokens.
func (t *Task) Spend(turns, tokens int) {
	t.mu.Lock()
	t.turns += turns
	t.tokens += tokens
	t.mu.Unlock()
}

// Exhausted reports whether a hard cap has been reached.
func (t *Task) Exhausted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exhaustedLocked()
}

func (t *Task) exhaustedLocked() bool {
	return (t.maxTurns > 0 && t.turns >= t.maxTurns) || (t.maxTokens > 0 && t.tokens >= t.maxTokens)
}

// InWrapUp reports whether remaining budget is inside the wrap-up reserve.
func (t *Task) InWrapUp() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exhaustedLocked() {
		return true
	}
	return inReserve(t.turns, t.maxTurns, t.reserve) || inReserve(t.tokens, t.maxTokens, t.reserve)
}

// CanStartIntent is false once the task is in wrap-up or exhausted.
func (t *Task) CanStartIntent() bool { return !t.InWrapUp() }

// Usage returns a snapshot.
func (t *Task) Usage() Usage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Usage{t.turns, t.maxTurns, t.tokens, t.maxTokens}
}

// NewIntent creates a child tracker; its caps are clamped by what the task has left.
func (t *Task) NewIntent(maxTurns, maxTokens int) *Intent {
	return &Intent{task: t, maxTurns: maxTurns, maxTokens: maxTokens}
}

func inReserve(used, max int, reserve float64) bool {
	if max <= 0 || reserve <= 0 {
		return false
	}
	held := int(float64(max) * reserve)
	if held < 1 {
		held = 1
	}
	return max-used <= held
}

// Intent tracks a single dispatched intent.
type Intent struct {
	task      *Task
	mu        sync.Mutex
	maxTurns  int
	maxTokens int
	turns     int
	tokens    int
}

// Allow returns ErrExhausted if another turn may not start.
func (i *Intent) Allow() error {
	if i.task.Exhausted() {
		return fmt.Errorf("task %w (%s)", ErrExhausted, i.task.Usage())
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.maxTurns > 0 && i.turns >= i.maxTurns {
		return fmt.Errorf("intent %w: turns %d/%d", ErrExhausted, i.turns, i.maxTurns)
	}
	if i.maxTokens > 0 && i.tokens >= i.maxTokens {
		return fmt.Errorf("intent %w: tokens %d/%d", ErrExhausted, i.tokens, i.maxTokens)
	}
	return nil
}

// Spend charges the intent and its task.
func (i *Intent) Spend(turns, tokens int) {
	i.mu.Lock()
	i.turns += turns
	i.tokens += tokens
	i.mu.Unlock()
	i.task.Spend(turns, tokens)
}

// LastTurn reports whether the next turn is the final one this intent may take
// (intent cap or task cap), or the task has entered wrap-up.
func (i *Intent) LastTurn() bool {
	if i.task.InWrapUp() {
		return true
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.maxTurns > 0 && i.turns+1 >= i.maxTurns
}

// Usage returns a snapshot.
func (i *Intent) Usage() Usage {
	i.mu.Lock()
	defer i.mu.Unlock()
	return Usage{i.turns, i.maxTurns, i.tokens, i.maxTokens}
}
