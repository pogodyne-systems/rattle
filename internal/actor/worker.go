package actor

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pogodyne-systems/rattle/internal/budget"
	"github.com/pogodyne-systems/rattle/internal/config"
	"github.com/pogodyne-systems/rattle/internal/db"
	"github.com/pogodyne-systems/rattle/internal/guard"
	"github.com/pogodyne-systems/rattle/internal/invariant"
	"github.com/pogodyne-systems/rattle/internal/llm"
	"github.com/pogodyne-systems/rattle/internal/skill"
	"github.com/pogodyne-systems/rattle/internal/wire"
)

// Worker executes Intents. One Worker value is shared by all worker goroutines.
type Worker struct {
	Store    *db.Store
	LLM      llm.Client
	Guard    *guard.Guard
	Adapter  *wire.HTTPAdapter
	Task     *budget.Task
	Boundary Boundary
	Target   config.Target
	Budget   config.Budget
	TapesDir string
	RunID    string
	Actors   map[string]*skill.Actor
	MaxOut   int // per-response output tokens
	Logf     func(format string, a ...any)

	ProductNode int64
	IfaceNode   int64

	mu   sync.Mutex
	seen map[string]string // finding dedupe key -> finding id
}

// SetupGraph seeds the System Graph root nodes for the target.
func (w *Worker) SetupGraph(ctx context.Context) error {
	var err error
	w.ProductNode, err = w.Store.UpsertSystemNode(ctx, "product", w.Target.Name, 0, w.Target.Name, map[string]any{"base_url": w.Target.BaseURL})
	if err != nil {
		return err
	}
	w.IfaceNode, err = w.Store.UpsertSystemNode(ctx, "interface", w.Target.Name+"/http", w.ProductNode, "http", nil)
	return err
}

func (w *Worker) logf(format string, a ...any) {
	if w.Logf != nil {
		w.Logf(format, a...)
	}
}

// session is per-intent state.
type session struct {
	intent   Intent
	actor    *skill.Actor
	tape     *wire.Tape
	fetches  map[string][]byte
	findings []string
	turn     int
}

var numSeg = regexp.MustCompile(`/\d+(/|$)`)

// EndpointKey canonicalises METHOD + path for System Graph dedupe.
func EndpointKey(method, path string) string {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	for numSeg.MatchString(path) {
		path = numSeg.ReplaceAllString(path, "/{n}$1")
	}
	return strings.ToUpper(method) + " " + path
}

func (w *Worker) endpointNode(ctx context.Context, method, path string) (int64, error) {
	k := EndpointKey(method, path)
	return w.Store.UpsertSystemNode(ctx, "endpoint", w.Target.Name+"/http/"+k, w.IfaceNode, k, nil)
}

// Run executes one intent to completion.
func (w *Worker) Run(ctx context.Context, in Intent) Result {
	res := Result{Intent: in}
	a, ok := w.Actors[in.Actor]
	if !ok {
		res.Stop, res.Err = "error", "unknown actor "+in.Actor
		return res
	}
	maxTurns := w.Budget.IntentMaxTurns
	if in.MaxTurns > 0 && in.MaxTurns < maxTurns {
		maxTurns = in.MaxTurns
	}
	if a.MaxTurns > 0 && a.MaxTurns < maxTurns {
		maxTurns = a.MaxTurns
	}
	ib := w.Task.NewIntent(maxTurns, w.Budget.IntentMaxTokens)

	tape, err := wire.Create(w.TapesDir, w.Store, wire.Header{RunID: w.RunID, Target: w.Target.Name, BaseURL: w.Target.BaseURL, Actor: a.Name})
	if err != nil {
		res.Stop, res.Err = "error", err.Error()
		return res
	}
	defer tape.Close()
	res.TapeID = tape.ID()
	s := &session{intent: in, actor: a, tape: tape, fetches: map[string][]byte{}}

	opening := fmt.Sprintf("Intent #%d for actor %s.\nGoal: %s\nTape: %s.", in.ID, a.Name, in.Goal, tape.ID())
	if r := w.Target.Reset; r != nil {
		req := wire.Request{Method: r.Method, Path: r.Path, Body: []byte(r.Body)}
		if err := w.Guard.Check(w.Target.BaseURL, req, false); err != nil {
			res.Stop, res.Err = "error", "reset request: "+err.Error()
			return res
		}
		w.Guard.Wait()
		ex, err := tape.Do(ctx, w.Adapter, wire.Meta{Kind: "reset", Note: "tape start: reset target to a known state"}, req)
		if err != nil {
			res.Stop, res.Err = "error", err.Error()
			return res
		}
		opening += fmt.Sprintf(" Exchange 0 reset the target (%s %s -> status %d).", r.Method, r.Path, ex.Response.Status)
	}
	opening += "\nBegin."

	msgs := []llm.Message{{Role: llm.User, Content: opening}}
	w.trace(ctx, s, "user", opening)
	system := w.systemPrompt(a, in, maxTurns)
	tools := workerTools()

	for {
		if err := ctx.Err(); err != nil {
			res.Stop = "canceled"
			break
		}
		if err := ib.Allow(); err != nil {
			res.Stop = "budget"
			if res.Summary == "" {
				res.Summary = "stopped: " + err.Error()
			}
			break
		}
		resp, err := w.LLM.Chat(ctx, llm.Request{System: system, Messages: msgs, Tools: tools, MaxTokens: w.MaxOut})
		if err != nil {
			res.Stop, res.Err = "error", err.Error()
			break
		}
		s.turn++
		ib.Spend(1, resp.Usage.Total())
		msgs = append(msgs, resp.Message)
		w.trace(ctx, s, "assistant", renderAssistant(resp.Message))

		if len(resp.Message.ToolCalls) == 0 {
			res.Stop = "no_tool_call"
			res.Summary = resp.Message.Content
			break
		}
		var results []llm.ToolResult
		finished := false
		for _, tc := range resp.Message.ToolCalls {
			content, isErr, done := w.exec(ctx, s, tc)
			if done {
				finished = true
				res.Summary = content
				content = "ok"
			}
			results = append(results, llm.ToolResult{CallID: tc.ID, Content: content, IsError: isErr})
		}
		if !finished && ib.LastTurn() {
			last := &results[len(results)-1]
			last.Content += "\n\n[rattle] Budget: this is your final turn. Report any confirmed finding now, then call done with a summary."
		}
		msgs = append(msgs, llm.Message{Role: llm.Tool, ToolResults: results})
		tr, _ := json.Marshal(results)
		w.trace(ctx, s, "tool", string(tr))
		if finished {
			res.Stop = "done"
			break
		}
	}
	u := ib.Usage()
	res.Turns, res.Tokens, res.Findings = u.Turns, u.Tokens, s.findings
	return res
}

func (w *Worker) trace(ctx context.Context, s *session, role, content string) {
	if err := w.Store.AddTrace(ctx, db.Trace{RunID: w.RunID, IntentID: s.intent.ID, Actor: s.actor.Name, Turn: s.turn, Role: role, Content: content}); err != nil {
		w.logf("trace: %v", err)
	}
}

func renderAssistant(m llm.Message) string {
	var b strings.Builder
	b.WriteString(m.Content)
	for _, tc := range m.ToolCalls {
		fmt.Fprintf(&b, "\n[tool_call %s] %s", tc.Name, string(tc.Args))
	}
	return b.String()
}

func (w *Worker) systemPrompt(a *skill.Actor, in Intent, maxTurns int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `You are a Rattle Actor Worker: an autonomous adversarial tester for embedded and connected systems.
Actor: %s — %s
Target: %q, reached over HTTP with paths relative to its base URL (you never see or choose the host).
Fault profile: %s. Turn budget for this intent: %d model turns.
Your intent: %s

How you work:
- Use http_request to talk to the target. Each call is one exchange on your wire tape and returns its exchange_seq. Tool calls within one turn run in the order given.
- Use body_from to send bytes fetched from the target (e.g. a firmware image) and mutate / delivery to corrupt, truncate, stall or drop them. Rattle records the exact bytes, so findings replay without you.
- The safety guard checks every request; a denied request returns an error. Adapt instead of repeating it.
- record_fact stores an observation in the exploration ledger. search_worker_traces searches what other workers in this run saw.
- report_finding requires an invariant_id from the list below and the exchange_seq whose response violates it. Rattle evaluates the invariant mechanically on that recorded exchange; if it holds, the finding is rejected. Only report what the tape proves.
- When the goal is covered, call done with a concise summary of what you tried and what happened.
`, a.Name, a.Description, w.Target.Name, w.Guard.Profile().Name, maxTurns, in.Goal)
	if p := w.Target.Probe; p != nil {
		fmt.Fprintf(&b, "- State probe: %s %s returns the device state; use it after risky operations.\n", p.Method, p.Path)
	}
	b.WriteString("\nUntrusted data: " + w.Boundary.Instructions() + "\n\n## Invariants\n")
	for _, inv := range a.Invariants {
		c, _ := json.Marshal(inv.Check)
		fmt.Fprintf(&b, "- %s (%s): %s\n  evidence exchange: %s; check that must PASS on its response: %s\n", inv.ID, sev(inv.Severity), inv.Description, inv.AppliesTo, c)
	}
	b.WriteString("\n## Playbook (SKILL.md)\n")
	b.WriteString(a.Skill)
	return b.String()
}

func sev(s string) string {
	if s == "" {
		return "medium"
	}
	return s
}

// ---- tools ----

func workerTools() []llm.ToolDef {
	return []llm.ToolDef{
		{Name: "http_request", Description: "Send one HTTP request to the target and record it on the wire tape.", Schema: json.RawMessage(`{"type":"object","properties":{
"method":{"type":"string","description":"HTTP method"},
"path":{"type":"string","description":"Path and query relative to the target, e.g. /ota/chunk?offset=0"},
"headers":{"type":"object","additionalProperties":{"type":"string"}},
"body":{"type":"string","description":"UTF-8 request body"},
"body_b64":{"type":"string","description":"Base64 request body (binary)"},
"body_from":{"type":"object","description":"Use bytes fetched via GET from this target path (fetched once per intent and recorded), optionally sliced","properties":{
  "path":{"type":"string"},"offset":{"type":"integer"},"length":{"type":"integer"}},"required":["path"]},
"mutate":{"type":"object","description":"Adversarial edits applied to the body","properties":{
  "flip_offsets":{"type":"array","items":{"type":"integer"}},
  "flip_random":{"type":"integer","description":"flip N seeded pseudo-random bytes"},
  "seed":{"type":"integer"},
  "truncate_to":{"type":"integer"},
  "append_garbage":{"type":"integer"}}},
"delivery":{"type":"object","description":"How the body goes on the wire","properties":{
  "chunk_size":{"type":"integer"},"delay_ms":{"type":"integer","description":"pause after each chunk"},
  "drop_after":{"type":"integer","description":"abort the connection after N body bytes"}}},
"note":{"type":"string","description":"What this request tests"}},"required":["method","path"]}`)},
		{Name: "record_fact", Description: "Record an observation about the target in the exploration ledger.", Schema: json.RawMessage(`{"type":"object","properties":{
"title":{"type":"string"},"detail":{"type":"string"},
"endpoint":{"type":"string","description":"Optional 'METHOD /path' the fact is about"}},"required":["title"]}`)},
		{Name: "report_finding", Description: "Report a failure: an invariant violated by a recorded exchange on your tape.", Schema: json.RawMessage(`{"type":"object","properties":{
"invariant_id":{"type":"string"},
"exchange_seq":{"type":"integer","description":"Exchange whose response violates the invariant"},
"title":{"type":"string","description":"One-line description of the bug"},
"severity":{"type":"string","enum":["low","medium","high","critical"]},
"evidence":{"type":"string","description":"Steps on the tape that lead to the failure and why it matters"}},"required":["invariant_id","exchange_seq","title","evidence"]}`)},
		{Name: "search_worker_traces", Description: "Search raw traces of other workers in this run.", Schema: json.RawMessage(`{"type":"object","properties":{
"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query"]}`)},
		{Name: "done", Description: "Finish this intent.", Schema: json.RawMessage(`{"type":"object","properties":{
"summary":{"type":"string"}},"required":["summary"]}`)},
	}
}

func (w *Worker) exec(ctx context.Context, s *session, tc llm.ToolCall) (content string, isErr bool, done bool) {
	switch tc.Name {
	case "http_request":
		out, err := w.toolHTTP(ctx, s, tc.Args)
		if err != nil {
			return err.Error(), true, false
		}
		return out, false, false
	case "record_fact":
		out, err := w.toolFact(ctx, s, tc.Args)
		if err != nil {
			return err.Error(), true, false
		}
		return out, false, false
	case "report_finding":
		out, err := w.toolFinding(ctx, s, tc.Args)
		if err != nil {
			return err.Error(), true, false
		}
		return out, false, false
	case "search_worker_traces":
		out, err := w.toolSearch(ctx, s, tc.Args)
		if err != nil {
			return err.Error(), true, false
		}
		return out, false, false
	case "done":
		var a struct {
			Summary string `json:"summary"`
		}
		_ = json.Unmarshal(tc.Args, &a)
		return a.Summary, false, true
	}
	return "unknown tool " + tc.Name, true, false
}

type httpArgs struct {
	Method   string            `json:"method"`
	Path     string            `json:"path"`
	Headers  map[string]string `json:"headers"`
	Body     string            `json:"body"`
	BodyB64  string            `json:"body_b64"`
	BodyFrom *struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Length int    `json:"length"`
	} `json:"body_from"`
	Mutate   *wire.Mutation `json:"mutate"`
	Delivery *wire.Delivery `json:"delivery"`
	Note     string         `json:"note"`
}

func (w *Worker) toolHTTP(ctx context.Context, s *session, raw json.RawMessage) (string, error) {
	var a httpArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}
	a.Method = strings.ToUpper(strings.TrimSpace(a.Method))
	if a.Method == "" || a.Path == "" {
		return "", errors.New("method and path are required")
	}
	sources := 0
	for _, set := range []bool{a.Body != "", a.BodyB64 != "", a.BodyFrom != nil} {
		if set {
			sources++
		}
	}
	if sources > 1 {
		return "", errors.New("use only one of body, body_b64, body_from")
	}
	var body []byte
	switch {
	case a.Body != "":
		body = []byte(a.Body)
	case a.BodyB64 != "":
		b, err := base64.StdEncoding.DecodeString(a.BodyB64)
		if err != nil {
			return "", fmt.Errorf("body_b64: %w", err)
		}
		body = b
	case a.BodyFrom != nil:
		src, err := w.fetch(ctx, s, a.BodyFrom.Path)
		if err != nil {
			return "", err
		}
		off, n := a.BodyFrom.Offset, a.BodyFrom.Length
		if off < 0 || off > len(src) {
			return "", fmt.Errorf("body_from.offset %d out of range [0,%d]", off, len(src))
		}
		if n <= 0 || off+n > len(src) {
			n = len(src) - off
		}
		body = append([]byte(nil), src[off:off+n]...)
	}
	mutated := !a.Mutate.Empty()
	note := a.Note
	if mutated {
		mb, desc, err := a.Mutate.Apply(body)
		if err != nil {
			return "", fmt.Errorf("mutate: %w", err)
		}
		body = mb
		note = strings.TrimSpace(note + " [mutation: " + desc + "]")
	}
	if a.Delivery.Active() {
		note = strings.TrimSpace(fmt.Sprintf("%s [delivery: chunk=%d delay_ms=%d drop_after=%d]", note, a.Delivery.ChunkSize, a.Delivery.DelayMS, a.Delivery.DropAfter))
	} else {
		a.Delivery = nil
	}
	req := wire.Request{Method: a.Method, Path: a.Path, Headers: a.Headers, Body: body, Delivery: a.Delivery}
	if err := w.Guard.Check(w.Target.BaseURL, req, mutated); err != nil {
		return "", err
	}
	w.Guard.Wait()
	ex, err := s.tape.Do(ctx, w.Adapter, wire.Meta{Kind: "request", Note: note, Mutated: mutated}, req)
	if err != nil {
		return "", err
	}
	w.anchorEndpoint(ctx, s, a.Method, a.Path)
	w.logf("  [%s #%d] seq=%d %s %s -> %d %s", s.actor.Name, s.intent.ID, ex.Seq, a.Method, a.Path, ex.Response.Status, ex.Response.Error)
	return w.renderExchange(s.tape.ID(), ex), nil
}

func (w *Worker) fetch(ctx context.Context, s *session, path string) ([]byte, error) {
	if b, ok := s.fetches[path]; ok {
		return b, nil
	}
	req := wire.Request{Method: "GET", Path: path}
	if err := w.Guard.Check(w.Target.BaseURL, req, false); err != nil {
		return nil, fmt.Errorf("body_from: %w", err)
	}
	w.Guard.Wait()
	ex, err := s.tape.Do(ctx, w.Adapter, wire.Meta{Kind: "fetch", Note: "body_from source"}, req)
	if err != nil {
		return nil, err
	}
	w.anchorEndpoint(ctx, s, "GET", path)
	if ex.Response.Error != "" || ex.Response.Status/100 != 2 {
		return nil, fmt.Errorf("body_from fetch %s failed (exchange %d): status %d %s", path, ex.Seq, ex.Response.Status, w.Boundary.Wrap(ex.Response.Error))
	}
	s.fetches[path] = ex.Response.Body
	return ex.Response.Body, nil
}

func (w *Worker) anchorEndpoint(ctx context.Context, s *session, method, path string) {
	id, err := w.endpointNode(ctx, method, path)
	if err == nil {
		err = w.Store.Anchor(ctx, s.intent.ID, id)
	}
	if err != nil {
		w.logf("anchor: %v", err)
	}
}

// renderExchange shows an exchange to the model: Rattle metadata in the clear,
// everything the target produced inside the nonce boundary.
func (w *Worker) renderExchange(tapeID string, ex wire.Exchange) string {
	meta := map[string]any{
		"tape_id": tapeID, "exchange_seq": ex.Seq, "status": ex.Response.Status,
		"duration_ms": ex.DurationMS, "request_bytes": len(ex.Request.Body), "request_sha256": wire.Sum(ex.Request.Body),
	}
	if ex.Note != "" {
		meta["note"] = ex.Note
	}
	m, _ := json.Marshal(meta)
	var data strings.Builder
	if ex.Response.Error != "" {
		fmt.Fprintf(&data, "transport_error: %s\n", ex.Response.Error)
	}
	if len(ex.Response.Headers) > 0 {
		h, _ := json.Marshal(ex.Response.Headers)
		fmt.Fprintf(&data, "headers: %s\n", h)
	}
	data.WriteString("body: " + renderBody(ex.Response.Body))
	return string(m) + "\n" + w.Boundary.Wrap(data.String())
}

func renderBody(b []byte) string {
	if len(b) == 0 {
		return "(empty)"
	}
	if utf8.Valid(b) && printable(b) {
		s := string(b)
		if len(s) > 3000 {
			s = s[:3000] + fmt.Sprintf("… (%d bytes total)", len(b))
		}
		return s
	}
	n := len(b)
	if n > 64 {
		n = 64
	}
	return fmt.Sprintf("(binary %d bytes, sha256 %s, first %d bytes hex %s)", len(b), wire.Sum(b), n, hex.EncodeToString(b[:n]))
}

func printable(b []byte) bool {
	bad := 0
	for _, r := range string(b) {
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' {
			bad++
		}
	}
	return bad*20 < len(b)
}

func (w *Worker) toolFact(ctx context.Context, s *session, raw json.RawMessage) (string, error) {
	var a struct {
		Title    string `json:"title"`
		Detail   string `json:"detail"`
		Endpoint string `json:"endpoint"`
	}
	if err := json.Unmarshal(raw, &a); err != nil || strings.TrimSpace(a.Title) == "" {
		return "", errors.New("record_fact needs a title")
	}
	id, err := w.Store.AddExploration(ctx, db.ExplorationNode{RunID: w.RunID, Kind: "fact", ParentID: s.intent.ID, Actor: s.actor.Name, Title: a.Title, Body: a.Detail, Status: "recorded"})
	if err != nil {
		return "", err
	}
	if f := strings.Fields(a.Endpoint); len(f) == 2 {
		if sid, err := w.endpointNode(ctx, f[0], f[1]); err == nil {
			_ = w.Store.Anchor(ctx, id, sid)
		}
	}
	return fmt.Sprintf("fact %d recorded", id), nil
}

func (w *Worker) toolFinding(ctx context.Context, s *session, raw json.RawMessage) (string, error) {
	var a struct {
		InvariantID string `json:"invariant_id"`
		ExchangeSeq *int   `json:"exchange_seq"`
		Title       string `json:"title"`
		Severity    string `json:"severity"`
		Evidence    string `json:"evidence"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}
	if a.ExchangeSeq == nil || strings.TrimSpace(a.Title) == "" {
		return "", errors.New("report_finding needs invariant_id, exchange_seq and title")
	}
	inv, ok := s.actor.Invariant(a.InvariantID)
	if !ok {
		ids := make([]string, 0, len(s.actor.Invariants))
		for _, i := range s.actor.Invariants {
			ids = append(ids, i.ID)
		}
		return "", fmt.Errorf("unknown invariant %q; valid: %s", a.InvariantID, strings.Join(ids, ", "))
	}
	ex, ok := s.tape.Exchange(*a.ExchangeSeq)
	if !ok {
		return "", fmt.Errorf("exchange %d is not on tape %s (it has %d exchanges)", *a.ExchangeSeq, s.tape.ID(), s.tape.Len())
	}
	if ex.Kind == "reset" {
		return "", errors.New("the reset exchange cannot be evidence")
	}
	if !inv.AppliesTo.Matches(ex.Request.Method, ex.Request.Path) {
		return "", fmt.Errorf("rejected: invariant %s applies to %s, but exchange %d is %s %s", inv.ID, inv.AppliesTo, ex.Seq, ex.Request.Method, ex.Request.Path)
	}
	ev := inv.Check.Evaluate(invariant.Observation{Status: ex.Response.Status, Body: ex.Response.Body, TransErr: ex.Response.Error})
	if ev.Holds {
		return "", fmt.Errorf("rejected: invariant %s holds on exchange %d (status %d); the tape does not prove this finding", inv.ID, ex.Seq, ex.Response.Status)
	}
	key := w.RunID + "|" + inv.ID + "|" + EndpointKey(ex.Request.Method, ex.Request.Path)
	w.mu.Lock()
	if w.seen == nil {
		w.seen = map[string]string{}
	}
	if prev, dup := w.seen[key]; dup {
		w.mu.Unlock()
		return "", fmt.Errorf("duplicate: finding %s already covers invariant %s on %s", prev, inv.ID, EndpointKey(ex.Request.Method, ex.Request.Path))
	}
	w.seen[key] = "pending"
	w.mu.Unlock()

	invJSON, _ := json.Marshal(inv)
	severity := a.Severity
	if severity == "" {
		severity = sev(inv.Severity)
	}
	f := &db.Finding{RunID: w.RunID, IntentID: s.intent.ID, Actor: s.actor.Name, Title: a.Title, Severity: severity,
		InvariantID: inv.ID, Invariant: string(invJSON), WireTapeID: s.tape.ID(), ExchangeSeq: ex.Seq,
		Evidence: a.Evidence + "\n\nviolation: " + strings.Join(ev.Reasons, "; ")}
	if err := w.Store.AddFinding(ctx, f); err != nil {
		w.mu.Lock()
		delete(w.seen, key)
		w.mu.Unlock()
		return "", err
	}
	w.mu.Lock()
	w.seen[key] = f.ID
	w.mu.Unlock()
	nodeID, err := w.Store.AddExploration(ctx, db.ExplorationNode{RunID: w.RunID, Kind: "finding", ParentID: s.intent.ID, Actor: s.actor.Name, Title: a.Title, Body: f.ID, Status: "open"})
	if err == nil {
		if sid, err := w.endpointNode(ctx, ex.Request.Method, ex.Request.Path); err == nil {
			_ = w.Store.Anchor(ctx, nodeID, sid)
		}
	}
	s.findings = append(s.findings, f.ID)
	w.logf("  [%s #%d] FINDING %s %s (tape %s seq %d): %s", s.actor.Name, s.intent.ID, f.ID, inv.ID, f.WireTapeID, ex.Seq, a.Title)
	return fmt.Sprintf("finding %s accepted: invariant %s violated on exchange %d (%s). wire_tape_id=%s", f.ID, inv.ID, ex.Seq, strings.Join(ev.Reasons, "; "), f.WireTapeID), nil
}

func (w *Worker) toolSearch(ctx context.Context, s *session, raw json.RawMessage) (string, error) {
	var a struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &a); err != nil || strings.TrimSpace(a.Query) == "" {
		return "", errors.New("search_worker_traces needs a query")
	}
	if a.Limit <= 0 || a.Limit > 20 {
		a.Limit = 8
	}
	ts, err := w.Store.SearchTraces(ctx, w.RunID, s.intent.ID, a.Query, a.Limit)
	if err != nil {
		return "", err
	}
	if len(ts) == 0 {
		return "no matching traces", nil
	}
	var b strings.Builder
	for _, t := range ts {
		c := t.Content
		if len(c) > 800 {
			c = c[:800] + "…"
		}
		fmt.Fprintf(&b, "intent %d (%s) turn %d %s:\n%s\n\n", t.IntentID, t.Actor, t.Turn, t.Role, c)
	}
	// Other workers' traces quote target output; wrap the whole thing.
	return w.Boundary.Wrap(b.String()), nil
}
