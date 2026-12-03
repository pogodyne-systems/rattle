package budget

import (
	"errors"
	"testing"
)

func TestTaskCapsAndReserve(t *testing.T) {
	task := NewTask(10, 0, 0.2)
	if task.InWrapUp() {
		t.Fatal("fresh task should not be in wrap-up")
	}
	task.Spend(7, 0)
	if task.InWrapUp() {
		t.Fatal("7/10 with 20% reserve should not be in wrap-up")
	}
	task.Spend(1, 0)
	if !task.InWrapUp() || task.CanStartIntent() {
		t.Fatal("8/10 should be in wrap-up")
	}
	if task.Exhausted() {
		t.Fatal("8/10 is not exhausted")
	}
	task.Spend(2, 0)
	if !task.Exhausted() {
		t.Fatal("10/10 should be exhausted")
	}
}

func TestIntentChargesTask(t *testing.T) {
	task := NewTask(100, 1000, 0.1)
	in := task.NewIntent(2, 0)
	if err := in.Allow(); err != nil {
		t.Fatal(err)
	}
	in.Spend(1, 300)
	if !in.LastTurn() {
		t.Fatal("1/2 turns: next turn is the last")
	}
	in.Spend(1, 300)
	if err := in.Allow(); !errors.Is(err, ErrExhausted) {
		t.Fatalf("want ErrExhausted, got %v", err)
	}
	if u := task.Usage(); u.Turns != 2 || u.Tokens != 600 {
		t.Fatalf("task usage = %+v", u)
	}
	in2 := task.NewIntent(0, 0)
	task.Spend(0, 400)
	if err := in2.Allow(); !errors.Is(err, ErrExhausted) {
		t.Fatalf("task token cap should block intent, got %v", err)
	}
}
