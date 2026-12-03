// Package guard is the PreToolUse safety guard: every request is checked
// against the target allow-list, method/path rules and the active fault
// profile before any byte reaches the wire. Live runs and replays use it alike.
package guard

import (
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pogodyne-systems/rattle/internal/config"
	"github.com/pogodyne-systems/rattle/internal/wire"
)

// Profile limits how adversarial traffic may be.
type Profile struct {
	Name          string
	AllowMutate   bool          // flipped/truncated/garbage bodies
	AllowPacing   bool          // chunked writes with delays (stalls, jitter)
	AllowDrop     bool          // aborting the link mid-body
	MaxDelay      time.Duration // per-chunk delay cap
	MaxTotalStall time.Duration // chunks*delay cap
}

// Profiles are the built-in fault profiles.
var Profiles = map[string]Profile{
	"quiet": {Name: "quiet"},
	"noisy": {Name: "noisy", AllowMutate: true, AllowPacing: true, MaxDelay: 2 * time.Second, MaxTotalStall: 15 * time.Second},
	"harsh": {Name: "harsh", AllowMutate: true, AllowPacing: true, AllowDrop: true, MaxDelay: 10 * time.Second, MaxTotalStall: 60 * time.Second},
}

// Guard enforces a config.Guard.
type Guard struct {
	cfg     config.Guard
	profile Profile
	mu      sync.Mutex
	last    time.Time
}

// New builds a guard; unknown profiles fall back to quiet.
func New(cfg config.Guard) *Guard {
	p, ok := Profiles[cfg.Profile]
	if !ok {
		p = Profiles["quiet"]
	}
	return &Guard{cfg: cfg, profile: p}
}

// Profile returns the active profile.
func (g *Guard) Profile() Profile { return g.profile }

// Denied is returned when the guard blocks a request.
type Denied struct{ Reason string }

func (d *Denied) Error() string { return "guard denied: " + d.Reason }

func deny(format string, a ...any) error { return &Denied{Reason: fmt.Sprintf(format, a...)} }

// Check validates a request against baseURL. mutated says whether the body was altered.
func (g *Guard) Check(baseURL string, req wire.Request, mutated bool) error {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return deny("bad base url %q", baseURL)
	}
	if !g.hostAllowed(u.Host) {
		return deny("host %q not in allow_hosts %v", u.Host, g.cfg.AllowHosts)
	}
	m := strings.ToUpper(req.Method)
	if !contains(g.cfg.AllowMethods, m) {
		return deny("method %s not in allow_methods %v", m, g.cfg.AllowMethods)
	}
	p := req.Path
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.Contains(p, "://") {
		return deny("path %q must be a relative path starting with a single /", p)
	}
	pathOnly := p
	if i := strings.IndexAny(pathOnly, "?#"); i >= 0 {
		pathOnly = pathOnly[:i]
	}
	if dec, err := url.PathUnescape(pathOnly); err != nil || strings.Contains(dec, "..") || strings.ContainsAny(dec, "\r\n") {
		return deny("path %q contains traversal or control characters", p)
	}
	if !hasPrefix(g.cfg.AllowPathPrefix, pathOnly) {
		return deny("path %q not under allow_path_prefixes %v", pathOnly, g.cfg.AllowPathPrefix)
	}
	if len(g.cfg.DenyPathPrefix) > 0 && hasPrefix(g.cfg.DenyPathPrefix, pathOnly) {
		return deny("path %q is under deny_path_prefixes %v", pathOnly, g.cfg.DenyPathPrefix)
	}
	for k, v := range req.Headers {
		if strings.EqualFold(k, "Host") {
			return deny("Host header override is not allowed")
		}
		if strings.ContainsAny(k+v, "\r\n") {
			return deny("header %q contains CR/LF", k)
		}
	}
	if g.cfg.MaxBodyBytes > 0 && len(req.Body) > g.cfg.MaxBodyBytes {
		return deny("body %d bytes exceeds max_body_bytes %d", len(req.Body), g.cfg.MaxBodyBytes)
	}
	if mutated && !g.profile.AllowMutate {
		return deny("profile %s forbids body mutation", g.profile.Name)
	}
	if d := req.Delivery; d.Active() {
		if (d.ChunkSize > 0 || d.DelayMS > 0) && !g.profile.AllowPacing {
			return deny("profile %s forbids paced delivery", g.profile.Name)
		}
		if d.DropAfter > 0 && !g.profile.AllowDrop {
			return deny("profile %s forbids dropping the link (use harsh)", g.profile.Name)
		}
		delay := time.Duration(d.DelayMS) * time.Millisecond
		if delay > g.profile.MaxDelay {
			return deny("delay_ms %d exceeds profile cap %s", d.DelayMS, g.profile.MaxDelay)
		}
		chunks := 1
		if d.ChunkSize > 0 {
			chunks = (len(req.Body) + d.ChunkSize - 1) / d.ChunkSize
		}
		if total := delay * time.Duration(chunks); total > g.profile.MaxTotalStall {
			return deny("total stall %s exceeds profile cap %s", total, g.profile.MaxTotalStall)
		}
		if d.ChunkSize < 0 || d.DelayMS < 0 || d.DropAfter < 0 {
			return deny("delivery values must be >= 0")
		}
	}
	return nil
}

// Wait enforces min_interval_ms between requests.
func (g *Guard) Wait() {
	if g.cfg.MinIntervalMS <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	gap := time.Duration(g.cfg.MinIntervalMS) * time.Millisecond
	if d := time.Until(g.last.Add(gap)); d > 0 {
		time.Sleep(d)
	}
	g.last = time.Now()
}

func (g *Guard) hostAllowed(host string) bool {
	for _, h := range g.cfg.AllowHosts {
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if strings.EqualFold(v, x) {
			return true
		}
	}
	return false
}

func hasPrefix(prefixes []string, p string) bool {
	for _, pre := range prefixes {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}
