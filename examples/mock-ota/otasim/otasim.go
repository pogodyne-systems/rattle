// Package otasim is a small HTTP OTA update target with seeded bugs, used to
// exercise rattle end to end without hardware. With Fixed=true every seeded
// bug is corrected, so replays of earlier findings classify as Fixed.
//
// Seeded bugs (Fixed=false):
//   - commit checks only the image size, never the SHA-256: corrupted images are
//     accepted, and the device then boot-loops because A/B rollback is missing.
//   - begin accepts a version older than the running one (downgrade).
//   - a chunk upload whose link drops mid-body leaves the device stuck in UPDATING;
//     abort cannot clear it, only /reset.
//   - committing a short (truncated) transfer returns 500 and sticks in UPDATING.
package otasim

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// ImageSize is the size of every simulated firmware image.
const ImageSize = 16384

// ChunkSize is the advertised chunk size.
const ChunkSize = 4096

// Versions available on the update server, oldest first.
var Versions = []string{"1.1.0", "1.2.0", "1.3.0"}

const factoryVersion = "1.2.0"

// Image returns the deterministic firmware bytes for a version.
func Image(version string) []byte {
	var seed uint64
	for _, c := range version {
		seed = seed*131 + uint64(c)
	}
	rng := rand.New(rand.NewPCG(seed, 42))
	b := make([]byte, ImageSize)
	for i := range b {
		b[i] = byte(rng.UintN(256))
	}
	copy(b, "PGFW"+version+"\x00")
	return b
}

// Digest is the hex SHA-256 of a version's image.
func Digest(version string) string {
	h := sha256.Sum256(Image(version))
	return hex.EncodeToString(h[:])
}

// Sim is the device + update server.
type Sim struct {
	Fixed bool

	mu        sync.Mutex
	state     string
	version   string
	slot      string
	pending   string
	expSize   int
	expSHA    string
	buf       []byte
	bootCount int
	lastErr   string
}

// New returns a factory-fresh simulator.
func New(fixed bool) *Sim {
	s := &Sim{Fixed: fixed}
	s.reset()
	return s
}

func (s *Sim) reset() {
	s.state, s.version, s.slot = "IDLE", factoryVersion, "A"
	s.pending, s.expSize, s.expSHA, s.buf, s.bootCount, s.lastErr = "", 0, "", nil, 1, ""
}

func knownVersion(v string) bool {
	for _, x := range Versions {
		if x == v {
			return true
		}
	}
	return false
}

func cmpVersion(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return len(pa) - len(pb)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Sim) statusLocked() map[string]any {
	return map[string]any{
		"state": s.state, "version": s.version, "active_slot": s.slot,
		"pending_version": s.pending, "received": len(s.buf), "expected_size": s.expSize,
		"boot_count": s.bootCount, "last_error": s.lastErr,
	}
}

// Handler returns the HTTP API.
func (s *Sim) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, 200, s.statusLocked())
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reset()
		writeJSON(w, 200, s.statusLocked())
	})
	mux.HandleFunc("GET /manifest", func(w http.ResponseWriter, r *http.Request) {
		v := r.URL.Query().Get("version")
		if v == "" {
			v = Versions[len(Versions)-1]
		}
		if !knownVersion(v) {
			writeJSON(w, 404, map[string]any{"error": "unknown version", "available": Versions})
			return
		}
		writeJSON(w, 200, map[string]any{
			"version": v, "size": ImageSize, "sha256": Digest(v), "chunk_size": ChunkSize,
			"url": "/firmware/" + v + ".bin", "available": Versions,
		})
	})
	mux.HandleFunc("GET /firmware/{file}", func(w http.ResponseWriter, r *http.Request) {
		v := strings.TrimSuffix(r.PathValue("file"), ".bin")
		if !knownVersion(v) {
			http.NotFound(w, r)
			return
		}
		img := Image(v)
		w.Header().Set("Content-Type", "application/octet-stream")
		if rg := r.Header.Get("Range"); rg != "" {
			var a, b int
			if n, _ := fmt.Sscanf(rg, "bytes=%d-%d", &a, &b); n >= 1 {
				if n == 1 || b >= len(img) {
					b = len(img) - 1
				}
				if a < 0 || a > b {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(img)))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(img[a : b+1])
				return
			}
		}
		w.Write(img)
	})
	mux.HandleFunc("POST /ota/begin", s.begin)
	mux.HandleFunc("PUT /ota/chunk", s.chunk)
	mux.HandleFunc("POST /ota/commit", s.commit)
	mux.HandleFunc("POST /ota/abort", s.abort)
	return mux
}

func (s *Sim) begin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
		Size    int    `json:"size"`
		SHA256  string `json:"sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"error": "bad json: " + err.Error()})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != "IDLE" {
		writeJSON(w, 409, map[string]any{"error": "busy", "state": s.state})
		return
	}
	if !knownVersion(req.Version) {
		writeJSON(w, 404, map[string]any{"error": "unknown version"})
		return
	}
	if req.Size <= 0 || req.Size > 1<<20 {
		writeJSON(w, 400, map[string]any{"error": "bad size"})
		return
	}
	if s.Fixed && cmpVersion(req.Version, s.version) <= 0 {
		writeJSON(w, 409, map[string]any{"error": "downgrade rejected", "running": s.version})
		return
	}
	s.state, s.pending, s.expSize, s.expSHA, s.buf, s.lastErr = "DOWNLOADING", req.Version, req.Size, strings.ToLower(req.SHA256), nil, ""
	writeJSON(w, 200, s.statusLocked())
}

func (s *Sim) chunk(w http.ResponseWriter, r *http.Request) {
	off, err := strconv.Atoi(r.URL.Query().Get("offset"))
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": "offset query parameter required"})
		return
	}
	s.mu.Lock()
	if s.state != "DOWNLOADING" {
		st := s.state
		s.mu.Unlock()
		writeJSON(w, 409, map[string]any{"error": "not downloading", "state": st})
		return
	}
	if off != len(s.buf) {
		exp := len(s.buf)
		s.mu.Unlock()
		writeJSON(w, 409, map[string]any{"error": "offset mismatch", "expected_offset": exp})
		return
	}
	// The buggy firmware marks flash as "in progress" before the body is fully read.
	if !s.Fixed {
		s.state = "UPDATING"
	}
	s.mu.Unlock()

	body, rerr := io.ReadAll(io.LimitReader(r.Body, 1<<20))

	s.mu.Lock()
	defer s.mu.Unlock()
	if rerr != nil {
		s.lastErr = "link dropped mid-chunk"
		if s.Fixed {
			// partial chunk discarded; transfer can resume at the same offset
			writeJSON(w, 400, map[string]any{"error": s.lastErr, "expected_offset": len(s.buf)})
			return
		}
		// bug: state left in UPDATING forever
		writeJSON(w, 400, map[string]any{"error": s.lastErr})
		return
	}
	if len(s.buf)+len(body) > s.expSize {
		if !s.Fixed {
			s.state = "DOWNLOADING"
		}
		writeJSON(w, 413, map[string]any{"error": "chunk exceeds declared size"})
		return
	}
	s.buf = append(s.buf, body...)
	s.state = "DOWNLOADING"
	writeJSON(w, 200, map[string]any{"received": len(s.buf), "expected_size": s.expSize})
}

func (s *Sim) commit(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != "DOWNLOADING" {
		writeJSON(w, 409, map[string]any{"error": "nothing to commit", "state": s.state})
		return
	}
	if len(s.buf) != s.expSize {
		if s.Fixed {
			writeJSON(w, 409, map[string]any{"error": "incomplete image", "received": len(s.buf), "expected_size": s.expSize})
			return
		}
		s.state, s.lastErr = "UPDATING", "flash incomplete"
		writeJSON(w, 500, map[string]any{"error": "flash incomplete"})
		return
	}
	sum := sha256.Sum256(s.buf)
	got := hex.EncodeToString(sum[:])
	if s.Fixed && (got != Digest(s.pending) || (s.expSHA != "" && got != s.expSHA)) {
		s.state, s.pending, s.buf, s.lastErr = "IDLE", "", nil, "image hash mismatch"
		writeJSON(w, 422, map[string]any{"error": "image hash mismatch", "sha256": got})
		return
	}
	// Bug path: size-only check. Swap slots and "reboot".
	s.bootCount++
	if s.slot == "A" {
		s.slot = "B"
	} else {
		s.slot = "A"
	}
	if got != Digest(s.pending) {
		// corrupted image boots into a loop; no rollback to the previous slot
		s.state, s.version, s.lastErr = "BOOT_LOOP", s.pending, "boot failed: image corrupt"
	} else {
		s.state, s.version = "IDLE", s.pending
	}
	s.pending, s.buf, s.expSize, s.expSHA = "", nil, 0, ""
	writeJSON(w, 200, map[string]any{"committed": true, "version": s.version, "rebooted": true})
}

func (s *Sim) abort(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.state == "DOWNLOADING", s.state == "UPDATING" && s.Fixed:
		s.state, s.pending, s.buf, s.expSize, s.expSHA = "IDLE", "", nil, 0, ""
		writeJSON(w, 200, s.statusLocked())
	case s.state == "UPDATING":
		writeJSON(w, 409, map[string]any{"error": "flash in progress", "state": s.state})
	default:
		writeJSON(w, 409, map[string]any{"error": "nothing to abort", "state": s.state})
	}
}
