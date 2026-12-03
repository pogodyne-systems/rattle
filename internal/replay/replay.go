// Package replay re-executes a recorded wire tape with zero LLM involvement
// and re-judges every finding on that tape with its stored invariant.
package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/pogodyne-systems/rattle/internal/db"
	"github.com/pogodyne-systems/rattle/internal/guard"
	"github.com/pogodyne-systems/rattle/internal/invariant"
	"github.com/pogodyne-systems/rattle/internal/wire"
)

// Verdict classifies a finding after replay.
type Verdict string

const (
	StillReproducible Verdict = "still_reproducible"
	Fixed             Verdict = "fixed"
	Inconclusive      Verdict = "inconclusive"
)

// FindingResult is the verdict for one finding.
type FindingResult struct {
	FindingID   string   `json:"finding_id"`
	Title       string   `json:"title"`
	InvariantID string   `json:"invariant_id"`
	ExchangeSeq int      `json:"exchange_seq"`
	Verdict     Verdict  `json:"verdict"`
	Reasons     []string `json:"reasons,omitempty"`
	Status      int      `json:"status"`
	Error       string   `json:"error,omitempty"`
}

// Result summarises one replay pass.
type Result struct {
	TapeID    string          `json:"tape_id"`
	BaseURL   string          `json:"base_url"`
	Exchanges int             `json:"exchanges"`
	Findings  []FindingResult `json:"findings"`
	LLMCalls  int             `json:"llm_calls"` // always 0: replay never touches an LLM
	Duration  time.Duration   `json:"duration_ns"`
}

// Replayer holds what a replay needs. It deliberately has no LLM field.
type Replayer struct {
	Store          *db.Store
	TapesDir       string
	Adapter        *wire.HTTPAdapter
	Guard          *guard.Guard // nil disables guard checks (tests only)
	BaseURL        string       // override the tape's recorded base URL
	PreserveTiming bool         // honour recorded inter-exchange gaps
}

// Replay re-sends every exchange on the tape and evaluates the tape's findings.
func (r *Replayer) Replay(ctx context.Context, tapeID string) (Result, error) {
	start := time.Now()
	h, exs, err := wire.Load(r.TapesDir, tapeID)
	if err != nil {
		return Result{}, err
	}
	base := h.BaseURL
	if r.BaseURL != "" {
		base = r.BaseURL
	}
	if r.Guard != nil {
		for _, ex := range exs {
			if err := r.Guard.Check(base, ex.Request, ex.Mutated); err != nil {
				return Result{}, fmt.Errorf("exchange %d: %w", ex.Seq, err)
			}
		}
	}
	fresh := make(map[int]wire.Response, len(exs))
	t0 := time.Now()
	for _, ex := range exs {
		if r.PreserveTiming {
			if d := time.Until(t0.Add(time.Duration(ex.OffsetMS) * time.Millisecond)); d > 0 {
				select {
				case <-time.After(d):
				case <-ctx.Done():
					return Result{}, ctx.Err()
				}
			}
		}
		if r.Guard != nil {
			r.Guard.Wait()
		}
		fresh[ex.Seq] = r.Adapter.Do(ctx, base, ex.Request)
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
	}
	res := Result{TapeID: tapeID, BaseURL: base, Exchanges: len(exs)}
	if r.Store == nil {
		res.Duration = time.Since(start)
		return res, nil
	}
	findings, err := r.Store.Findings(ctx, "", tapeID)
	if err != nil {
		return res, err
	}
	for _, f := range findings {
		fr := FindingResult{FindingID: f.ID, Title: f.Title, InvariantID: f.InvariantID, ExchangeSeq: f.ExchangeSeq}
		var inv invariant.Invariant
		resp, ok := fresh[f.ExchangeSeq]
		switch {
		case json.Unmarshal([]byte(f.Invariant), &inv) != nil:
			fr.Verdict, fr.Error = Inconclusive, "stored invariant is not valid JSON"
		case !ok:
			fr.Verdict, fr.Error = Inconclusive, fmt.Sprintf("exchange %d not on tape", f.ExchangeSeq)
		default:
			ev := inv.Check.Evaluate(invariant.Observation{Status: resp.Status, Body: resp.Body, TransErr: resp.Error})
			fr.Status, fr.Reasons = resp.Status, ev.Reasons
			if ev.Holds {
				fr.Verdict = Fixed
			} else {
				fr.Verdict = StillReproducible
			}
		}
		detail, _ := json.Marshal(fr)
		if err := r.Store.RecordReplay(ctx, tapeID, f.ID, string(fr.Verdict), string(detail), 0); err != nil {
			return res, err
		}
		res.Findings = append(res.Findings, fr)
	}
	res.Duration = time.Since(start)
	return res, nil
}
