// Package invariant defines declarative, LLM-free checks over a single
// recorded wire exchange. An Actor's invariants.yaml lists them; a finding
// is only accepted when its invariant is violated on the recorded exchange,
// and replay re-judges the same check against fresh responses.
package invariant

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Invariant is one property the target must hold.
type Invariant struct {
	ID          string `yaml:"id" json:"id"`
	Description string `yaml:"description" json:"description"`
	Severity    string `yaml:"severity" json:"severity"`
	AppliesTo   *Scope `yaml:"applies_to" json:"applies_to,omitempty"`
	Check       Check  `yaml:"check" json:"check"`
}

// Scope restricts which exchanges may serve as evidence for an invariant.
type Scope struct {
	Method     string `yaml:"method" json:"method,omitempty"`
	PathPrefix string `yaml:"path_prefix" json:"path_prefix,omitempty"`
}

// Matches reports whether an exchange's request is in scope.
func (s *Scope) Matches(method, path string) bool {
	if s == nil {
		return true
	}
	if s.Method != "" && !strings.EqualFold(s.Method, method) {
		return false
	}
	return s.PathPrefix == "" || strings.HasPrefix(path, s.PathPrefix)
}

func (s *Scope) String() string {
	if s == nil {
		return "any exchange"
	}
	m := s.Method
	if m == "" {
		m = "*"
	}
	return m + " " + s.PathPrefix + "*"
}

// Check passes only when every populated condition holds. A violation is a failed check.
type Check struct {
	StatusIn        []int             `yaml:"status_in" json:"status_in,omitempty"`
	StatusNotIn     []int             `yaml:"status_not_in" json:"status_not_in,omitempty"`
	NoTransportErr  bool              `yaml:"no_transport_error" json:"no_transport_error,omitempty"`
	BodyContains    []string          `yaml:"body_contains" json:"body_contains,omitempty"`
	BodyNotContains []string          `yaml:"body_not_contains" json:"body_not_contains,omitempty"`
	JSONEquals      map[string]string `yaml:"json_equals" json:"json_equals,omitempty"`
	JSONNotEquals   map[string]string `yaml:"json_not_equals" json:"json_not_equals,omitempty"`
}

// Observation is the part of a response an invariant looks at.
type Observation struct {
	Status   int
	Body     []byte
	TransErr string
}

// Result of evaluating a check.
type Result struct {
	Holds   bool
	Reasons []string // why it was violated
}

// Empty reports whether the check has no conditions.
func (c Check) Empty() bool {
	return len(c.StatusIn) == 0 && len(c.StatusNotIn) == 0 && !c.NoTransportErr &&
		len(c.BodyContains) == 0 && len(c.BodyNotContains) == 0 &&
		len(c.JSONEquals) == 0 && len(c.JSONNotEquals) == 0
}

// Validate rejects malformed invariants.
func (inv Invariant) Validate() error {
	if inv.ID == "" {
		return fmt.Errorf("invariant without id")
	}
	if inv.Check.Empty() {
		return fmt.Errorf("invariant %s: check has no conditions", inv.ID)
	}
	return nil
}

// Evaluate runs the check against an observation.
func (c Check) Evaluate(o Observation) Result {
	var reasons []string
	if c.NoTransportErr && o.TransErr != "" {
		reasons = append(reasons, "transport error: "+o.TransErr)
	}
	if len(c.StatusIn) > 0 && !containsInt(c.StatusIn, o.Status) {
		reasons = append(reasons, fmt.Sprintf("status %d not in %v", o.Status, c.StatusIn))
	}
	if len(c.StatusNotIn) > 0 && containsInt(c.StatusNotIn, o.Status) {
		reasons = append(reasons, fmt.Sprintf("status %d in forbidden %v", o.Status, c.StatusNotIn))
	}
	for _, s := range c.BodyContains {
		if !bytes.Contains(o.Body, []byte(s)) {
			reasons = append(reasons, fmt.Sprintf("body missing %q", s))
		}
	}
	for _, s := range c.BodyNotContains {
		if bytes.Contains(o.Body, []byte(s)) {
			reasons = append(reasons, fmt.Sprintf("body contains forbidden %q", s))
		}
	}
	if len(c.JSONEquals) > 0 || len(c.JSONNotEquals) > 0 {
		var doc any
		jsonErr := json.Unmarshal(o.Body, &doc)
		for path, want := range c.JSONEquals {
			got, ok := lookup(doc, path)
			if jsonErr != nil || !ok || got != want {
				reasons = append(reasons, fmt.Sprintf("json %s = %q, want %q", path, got, want))
			}
		}
		for path, bad := range c.JSONNotEquals {
			if got, ok := lookup(doc, path); jsonErr == nil && ok && got == bad {
				reasons = append(reasons, fmt.Sprintf("json %s = %q (forbidden)", path, got))
			}
		}
	}
	return Result{Holds: len(reasons) == 0, Reasons: reasons}
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// lookup resolves a dotted path ("a.b.0.c") to a string form of the value.
func lookup(doc any, path string) (string, bool) {
	cur := doc
	for _, part := range strings.Split(path, ".") {
		switch v := cur.(type) {
		case map[string]any:
			n, ok := v[part]
			if !ok {
				return "", false
			}
			cur = n
		case []any:
			var idx int
			if _, err := fmt.Sscanf(part, "%d", &idx); err != nil || idx < 0 || idx >= len(v) {
				return "", false
			}
			cur = v[idx]
		default:
			return "", false
		}
	}
	switch v := cur.(type) {
	case string:
		return v, true
	case nil:
		return "null", true
	default:
		b, _ := json.Marshal(v)
		return string(b), true
	}
}
