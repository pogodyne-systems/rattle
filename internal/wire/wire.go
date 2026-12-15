// Package wire records every byte sent to and received from the target.
//
// A tape is a JSONL file: a header line followed by one line per exchange.
// Request bodies are stored as the exact bytes put on the wire (after any
// mutation), together with the delivery plan (chunking, delays, drops), so
// replay needs no LLM and no knowledge of how the bytes were derived.
package wire

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pogodyne-systems/rattle/internal/db"
)

// TapeVersion is bumped on incompatible tape format changes.
const TapeVersion = 1

// Delivery controls how a request body is put on the wire.
type Delivery struct {
	ChunkSize int `json:"chunk_size,omitempty"` // bytes per write; 0 = one write
	DelayMS   int `json:"delay_ms,omitempty"`   // pause after each chunk
	DropAfter int `json:"drop_after,omitempty"` // abort the connection after N body bytes (0 = never)
}

// Active reports whether the plan differs from a plain single write.
func (d *Delivery) Active() bool {
	return d != nil && (d.ChunkSize > 0 || d.DelayMS > 0 || d.DropAfter > 0)
}

// Request is an outbound HTTP request relative to the target base URL.
type Request struct {
	Method   string            `json:"method"`
	Path     string            `json:"path"`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     []byte            `json:"body,omitempty"`
	Delivery *Delivery         `json:"delivery,omitempty"`
}

// Response is what came back (or the transport error).
type Response struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// Exchange is one request/response pair on a tape.
type Exchange struct {
	Type       string   `json:"type"` // "exchange"
	Seq        int      `json:"seq"`
	Kind       string   `json:"kind"` // reset | request | fetch | probe
	Note       string   `json:"note,omitempty"`
	Mutated    bool     `json:"mutated,omitempty"`
	OffsetMS   int64    `json:"offset_ms"`
	DurationMS int64    `json:"duration_ms"`
	Request    Request  `json:"request"`
	Response   Response `json:"response"`
}

// Header is the first line of a tape.
type Header struct {
	Type      string `json:"type"` // "header"
	Version   int    `json:"version"`
	TapeID    string `json:"tape_id"`
	RunID     string `json:"run_id"`
	Target    string `json:"target"`
	BaseURL   string `json:"base_url"`
	Actor     string `json:"actor,omitempty"`
	CreatedAt string `json:"created_at"`
}

// NewTapeID returns a fresh random tape id.
func NewTapeID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "tape_" + hex.EncodeToString(b)
}

var tapeIDRe = regexp.MustCompile(`^tape_[0-9a-f]{16}$`)

// ValidTapeID guards file lookups.
func ValidTapeID(id string) bool { return tapeIDRe.MatchString(id) }

// Tape is an open, append-only recording.
type Tape struct {
	Header Header
	mu     sync.Mutex
	f      *os.File
	store  *db.Store
	seq    int
	start  time.Time
	ex     []Exchange
}

// Create opens a new tape file in dir. store may be nil (no wire_events index).
func Create(dir string, store *db.Store, h Header) (*Tape, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if h.TapeID == "" {
		h.TapeID = NewTapeID()
	}
	h.Type, h.Version = "header", TapeVersion
	h.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	f, err := os.OpenFile(filepath.Join(dir, h.TapeID+".jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	t := &Tape{Header: h, f: f, store: store, start: time.Now()}
	if err := t.writeLine(h); err != nil {
		f.Close()
		return nil, err
	}
	return t, nil
}

func (t *Tape) writeLine(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := t.f.Write(b); err != nil {
		return err
	}
	return t.f.Sync()
}

// ID returns the tape id.
func (t *Tape) ID() string { return t.Header.TapeID }

// Meta labels an exchange.
type Meta struct {
	Kind    string // reset | request | fetch | probe
	Note    string // mutation / intent notes
	Mutated bool   // body was altered from its source
}

// Do sends req through the adapter and records the exchange.
func (t *Tape) Do(ctx context.Context, a *HTTPAdapter, m Meta, req Request) (Exchange, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	started := time.Now()
	resp := a.Do(ctx, t.Header.BaseURL, req)
	ex := Exchange{
		Type: "exchange", Seq: t.seq, Kind: m.Kind, Note: m.Note, Mutated: m.Mutated,
		OffsetMS:   started.Sub(t.start).Milliseconds(),
		DurationMS: time.Since(started).Milliseconds(),
		Request:    req, Response: resp,
	}
	if err := t.writeLine(ex); err != nil {
		return ex, fmt.Errorf("write tape: %w", err)
	}
	if t.store != nil {
		if err := t.store.AddWireEvent(ctx, db.WireEvent{
			RunID: t.Header.RunID, TapeID: t.Header.TapeID, Seq: ex.Seq, Kind: m.Kind,
			Method: req.Method, Path: req.Path, Status: resp.Status,
			ReqBytes: len(req.Body), RespBytes: len(resp.Body),
			ReqSHA256: Sum(req.Body), RespSHA256: Sum(resp.Body),
			Error: resp.Error, DurationMS: ex.DurationMS,
		}); err != nil {
			return ex, fmt.Errorf("index wire event: %w", err)
		}
	}
	t.seq++
	t.ex = append(t.ex, ex)
	return ex, nil
}

// Exchange returns a recorded exchange by seq.
func (t *Tape) Exchange(seq int) (Exchange, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if seq < 0 || seq >= len(t.ex) {
		return Exchange{}, false
	}
	return t.ex[seq], true
}

// Len is the number of exchanges recorded.
func (t *Tape) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.ex)
}

// Close flushes and closes the file.
func (t *Tape) Close() error { return t.f.Close() }

// Load reads a tape from dir.
func Load(dir, id string) (Header, []Exchange, error) {
	var h Header
	if !ValidTapeID(id) {
		return h, nil, fmt.Errorf("invalid tape id %q", id)
	}
	f, err := os.Open(filepath.Join(dir, id+".jsonl"))
	if err != nil {
		return h, nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	var out []Exchange
	line := 0
	for sc.Scan() {
		line++
		if line == 1 {
			if err := json.Unmarshal(sc.Bytes(), &h); err != nil || h.Type != "header" {
				return h, nil, fmt.Errorf("tape %s: bad header", id)
			}
			if h.Version > TapeVersion {
				return h, nil, fmt.Errorf("tape %s: version %d newer than supported %d", id, h.Version, TapeVersion)
			}
			continue
		}
		var ex Exchange
		if err := json.Unmarshal(sc.Bytes(), &ex); err != nil {
			return h, nil, fmt.Errorf("tape %s line %d: %w", id, line, err)
		}
		out = append(out, ex)
	}
	if err := sc.Err(); err != nil {
		return h, nil, err
	}
	if line == 0 {
		return h, nil, fmt.Errorf("tape %s: empty", id)
	}
	return h, out, nil
}

// Sum is a hex sha256.
func Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// ---- HTTP adapter ----

// ErrDropped is the error injected when a delivery plan drops the link.
var ErrDropped = errors.New("rattle: link dropped by delivery plan")

// HTTPAdapter executes requests against a base URL.
type HTTPAdapter struct {
	Client *http.Client
}

// NewHTTPAdapter builds an adapter with the given timeout. Keep-alives are
// disabled so every exchange starts on a fresh connection, which keeps
// replays independent of connection-reuse state.
func NewHTTPAdapter(timeout time.Duration) *HTTPAdapter {
	tr := &http.Transport{DisableKeepAlives: true, Proxy: nil}
	return &HTTPAdapter{Client: &http.Client{Timeout: timeout, Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Do performs req. Transport failures are returned in Response.Error, never as a Go error,
// because a dropped link is a legitimate observation.
func (a *HTTPAdapter) Do(ctx context.Context, baseURL string, req Request) Response {
	url := strings.TrimRight(baseURL, "/") + req.Path
	var body io.Reader
	if len(req.Body) > 0 || req.Delivery.Active() {
		if req.Delivery.Active() {
			body = paced(ctx, req.Body, req.Delivery)
		} else {
			body = bytes.NewReader(req.Body)
		}
	}
	hr, err := http.NewRequestWithContext(ctx, req.Method, url, body)
	if err != nil {
		return Response{Error: err.Error()}
	}
	hr.ContentLength = int64(len(req.Body))
	if len(req.Body) == 0 {
		hr.Body = http.NoBody
	}
	keys := make([]string, 0, len(req.Headers))
	for k := range req.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		hr.Header.Set(k, req.Headers[k])
	}
	if hr.Header.Get("User-Agent") == "" {
		hr.Header.Set("User-Agent", "rattle/0.1")
	}
	res, err := a.Client.Do(hr)
	if err != nil {
		return Response{Error: err.Error()}
	}
	defer res.Body.Close()
	b, rerr := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	out := Response{Status: res.StatusCode, Body: b, Headers: map[string]string{}}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Retry-After", "Location"} {
		if v := res.Header.Get(k); v != "" {
			out.Headers[k] = v
		}
	}
	if rerr != nil {
		out.Error = "read body: " + rerr.Error()
	}
	return out
}

// paced streams body according to d through a pipe.
func paced(ctx context.Context, body []byte, d *Delivery) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		chunk := d.ChunkSize
		if chunk <= 0 {
			chunk = len(body)
			if chunk == 0 {
				chunk = 1
			}
		}
		sent := 0
		for sent < len(body) {
			if d.DropAfter > 0 && sent >= d.DropAfter {
				pw.CloseWithError(ErrDropped)
				return
			}
			n := chunk
			if sent+n > len(body) {
				n = len(body) - sent
			}
			if d.DropAfter > 0 && sent+n > d.DropAfter {
				n = d.DropAfter - sent
			}
			if _, err := pw.Write(body[sent : sent+n]); err != nil {
				return
			}
			sent += n
			if d.DelayMS > 0 {
				select {
				case <-time.After(time.Duration(d.DelayMS) * time.Millisecond):
				case <-ctx.Done():
					pw.CloseWithError(ctx.Err())
					return
				}
			}
		}
		if d.DropAfter > 0 && sent >= d.DropAfter && sent < len(body) {
			pw.CloseWithError(ErrDropped)
			return
		}
		pw.Close()
	}()
	return pr
}
