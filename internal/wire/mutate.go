package wire

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
)

// Mutation describes adversarial edits applied to a body before it is sent.
// The tape stores the resulting bytes, so mutations never need re-deriving on replay.
type Mutation struct {
	FlipOffsets   []int  `json:"flip_offsets,omitempty"`   // XOR 0xFF at these byte offsets
	FlipRandom    int    `json:"flip_random,omitempty"`    // flip N pseudo-random bytes (seeded)
	Seed          uint64 `json:"seed,omitempty"`           // seed for FlipRandom / AppendGarbage
	TruncateTo    *int   `json:"truncate_to,omitempty"`    // keep only the first N bytes
	AppendGarbage int    `json:"append_garbage,omitempty"` // append N pseudo-random bytes
}

// Empty reports whether no mutation is requested.
func (m *Mutation) Empty() bool {
	return m == nil || (len(m.FlipOffsets) == 0 && m.FlipRandom == 0 && m.TruncateTo == nil && m.AppendGarbage == 0)
}

// Apply returns a mutated copy of b and a human-readable description.
func (m *Mutation) Apply(b []byte) ([]byte, string, error) {
	out := append([]byte(nil), b...)
	if m.Empty() {
		return out, "", nil
	}
	var notes []string
	rng := rand.New(rand.NewPCG(m.Seed, m.Seed^0x9e3779b97f4a7c15))
	for _, off := range m.FlipOffsets {
		if off < 0 || off >= len(out) {
			return nil, "", fmt.Errorf("flip offset %d out of range [0,%d)", off, len(out))
		}
		out[off] ^= 0xFF
	}
	if len(m.FlipOffsets) > 0 {
		notes = append(notes, fmt.Sprintf("flipped bytes at %v", m.FlipOffsets))
	}
	if m.FlipRandom > 0 {
		if len(out) == 0 {
			return nil, "", fmt.Errorf("flip_random on empty body")
		}
		seen := map[int]bool{}
		for len(seen) < m.FlipRandom && len(seen) < len(out) {
			seen[rng.IntN(len(out))] = true
		}
		offs := make([]int, 0, len(seen))
		for o := range seen {
			offs = append(offs, o)
		}
		sort.Ints(offs)
		for _, o := range offs {
			out[o] ^= 0xFF
		}
		notes = append(notes, fmt.Sprintf("flipped %d random bytes (seed %d) at %v", len(offs), m.Seed, offs))
	}
	if m.TruncateTo != nil {
		n := *m.TruncateTo
		if n < 0 || n > len(out) {
			return nil, "", fmt.Errorf("truncate_to %d out of range [0,%d]", n, len(out))
		}
		out = out[:n]
		notes = append(notes, fmt.Sprintf("truncated to %d bytes", n))
	}
	if m.AppendGarbage > 0 {
		g := make([]byte, m.AppendGarbage)
		for i := range g {
			g[i] = byte(rng.UintN(256))
		}
		out = append(out, g...)
		notes = append(notes, fmt.Sprintf("appended %d garbage bytes", m.AppendGarbage))
	}
	return out, strings.Join(notes, "; "), nil
}
