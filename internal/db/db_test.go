package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StartRun(ctx, "run1", "{}"); err != nil {
		t.Fatal(err)
	}
	p, _ := s.UpsertSystemNode(ctx, "product", "p", 0, "p", nil)
	e1, _ := s.UpsertSystemNode(ctx, "endpoint", "p/http/GET /a", p, "GET /a", nil)
	e2, _ := s.UpsertSystemNode(ctx, "endpoint", "p/http/GET /a", p, "GET /a", nil)
	if e1 != e2 {
		t.Fatalf("dedupe failed: %d vs %d", e1, e2)
	}
	fp1, _ := s.Fingerprint(ctx, "run1")
	in, err := s.AddExploration(ctx, ExplorationNode{RunID: "run1", Kind: "intent", Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Anchor(ctx, in, e1); err != nil {
		t.Fatal(err)
	}
	fp2, _ := s.Fingerprint(ctx, "run1")
	if fp1 == fp2 {
		t.Fatal("fingerprint should change")
	}
	f := &Finding{RunID: "run1", IntentID: in, Actor: "a", Title: "x", Severity: "high", InvariantID: "i", Invariant: "{}", WireTapeID: "tape_1", ExchangeSeq: 3, Evidence: "e"}
	if err := s.AddFinding(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReplay(ctx, "tape_1", f.ID, "still_reproducible", "", 0); err != nil {
		t.Fatal(err)
	}
	got, err := s.Finding(ctx, f.ID)
	if err != nil || got.Status != "reproducible" || got.ReplayCount != 1 {
		t.Fatalf("finding = %+v, %v", got, err)
	}
	s.Close()
	// reopen: migrations are idempotent
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cov, _ := s.Coverage(ctx)
	if len(cov) != 2 {
		t.Fatalf("coverage = %+v", cov)
	}
	s.Close()
}
