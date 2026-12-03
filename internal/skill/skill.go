// Package skill loads domain packs and their declarative Actors.
//
// A pack is a directory with an optional pack.yaml and one sub-directory per
// Actor. Each Actor directory holds SKILL.md (the adversarial playbook the
// LLM follows), actor.yaml (metadata, goals, caps) and invariants.yaml (the
// deterministic checks a finding must violate).
package skill

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/pogodyne-systems/rattle/internal/config"
	"github.com/pogodyne-systems/rattle/internal/invariant"
)

// Pack is a loaded domain pack.
type Pack struct {
	Name        string   `yaml:"name"`
	Version     string   `yaml:"version"`
	Description string   `yaml:"description"`
	Dir         string   `yaml:"-"`
	Actors      []*Actor `yaml:"-"`
}

// Actor is one declarative Actor.
type Actor struct {
	Name        string   `yaml:"name"`
	Version     string   `yaml:"version"`
	Description string   `yaml:"description"`
	Interface   string   `yaml:"interface"` // http (v0.1)
	Profile     string   `yaml:"profile"`   // minimum guard profile the Actor needs
	MaxTurns    int      `yaml:"max_turns"`
	Goals       []string `yaml:"goals"`
	Tags        []string `yaml:"tags"`

	Pack       string                `yaml:"-"`
	Dir        string                `yaml:"-"`
	Skill      string                `yaml:"-"` // SKILL.md body
	Invariants []invariant.Invariant `yaml:"-"`
}

// Invariant looks up an invariant by id.
func (a *Actor) Invariant(id string) (invariant.Invariant, bool) {
	for _, inv := range a.Invariants {
		if inv.ID == id {
			return inv, true
		}
	}
	return invariant.Invariant{}, false
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// LoadActor reads one Actor directory.
func LoadActor(dir string) (*Actor, error) {
	var a Actor
	raw, err := os.ReadFile(filepath.Join(dir, "actor.yaml"))
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("%s/actor.yaml: %w", dir, err)
	}
	if a.Name == "" {
		a.Name = filepath.Base(dir)
	}
	if !nameRe.MatchString(a.Name) {
		return nil, fmt.Errorf("%s: actor name %q must be lowercase kebab-case", dir, a.Name)
	}
	if a.Interface == "" {
		a.Interface = "http"
	}
	if a.Interface != "http" {
		return nil, fmt.Errorf("actor %s: interface %q not supported in v0.1 (http only)", a.Name, a.Interface)
	}
	md, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		return nil, fmt.Errorf("actor %s: %w", a.Name, err)
	}
	a.Skill = stripFrontMatter(string(md))
	invRaw, err := os.ReadFile(filepath.Join(dir, "invariants.yaml"))
	if err != nil {
		return nil, fmt.Errorf("actor %s: %w", a.Name, err)
	}
	var invs struct {
		Invariants []invariant.Invariant `yaml:"invariants"`
	}
	if err := yaml.Unmarshal(invRaw, &invs); err != nil {
		return nil, fmt.Errorf("actor %s invariants.yaml: %w", a.Name, err)
	}
	if len(invs.Invariants) == 0 {
		return nil, fmt.Errorf("actor %s: invariants.yaml declares no invariants", a.Name)
	}
	seen := map[string]bool{}
	for _, inv := range invs.Invariants {
		if err := inv.Validate(); err != nil {
			return nil, fmt.Errorf("actor %s: %w", a.Name, err)
		}
		if seen[inv.ID] {
			return nil, fmt.Errorf("actor %s: duplicate invariant %s", a.Name, inv.ID)
		}
		seen[inv.ID] = true
	}
	a.Invariants = invs.Invariants
	a.Dir = dir
	return &a, nil
}

// LoadPack reads a pack directory. A directory that is itself an Actor is a one-Actor pack.
func LoadPack(dir string) (*Pack, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	p := &Pack{Name: filepath.Base(abs), Dir: abs}
	if raw, err := os.ReadFile(filepath.Join(abs, "pack.yaml")); err == nil {
		if err := yaml.Unmarshal(raw, p); err != nil {
			return nil, fmt.Errorf("%s/pack.yaml: %w", abs, err)
		}
	}
	if _, err := os.Stat(filepath.Join(abs, "actor.yaml")); err == nil {
		a, err := LoadActor(abs)
		if err != nil {
			return nil, err
		}
		a.Pack = p.Name
		p.Actors = []*Actor{a}
		return p, nil
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		sub := filepath.Join(abs, e.Name())
		if _, err := os.Stat(filepath.Join(sub, "actor.yaml")); err != nil {
			continue
		}
		a, err := LoadActor(sub)
		if err != nil {
			return nil, err
		}
		a.Pack = p.Name
		p.Actors = append(p.Actors, a)
	}
	if len(p.Actors) == 0 {
		return nil, fmt.Errorf("pack %s: no actors found", abs)
	}
	sort.Slice(p.Actors, func(i, j int) bool { return p.Actors[i].Name < p.Actors[j].Name })
	return p, nil
}

// Resolve turns an actors[] entry into a local directory: a path that exists
// (relative to the config dir) wins; otherwise a git source + ref is cloned
// into the pack cache once and reused.
func Resolve(ref config.ActorRef, cfgDir, cacheDir string) (string, error) {
	src := ref.Source
	local := src
	if !filepath.IsAbs(local) {
		local = filepath.Join(cfgDir, local)
	}
	if st, err := os.Stat(local); err == nil && st.IsDir() {
		return local, nil
	}
	if strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") {
		return "", fmt.Errorf("pack path %s does not exist", local)
	}
	if ref.Ref == "" {
		return "", fmt.Errorf("pack %s: remote sources need a ref (git tag)", src)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$`).MatchString(src) || strings.Contains(src, "..") {
		return "", fmt.Errorf("pack source %q is not a host/owner/repo path", src)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9._/-]+$`).MatchString(ref.Ref) || strings.HasPrefix(ref.Ref, "-") {
		return "", fmt.Errorf("pack ref %q is not a valid tag", ref.Ref)
	}
	dest := filepath.Join(cacheDir, filepath.FromSlash(src)+"@"+ref.Ref)
	if _, err := os.Stat(filepath.Join(dest, ".rattle-complete")); err == nil {
		return dest, nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", err
	}
	os.RemoveAll(dest)
	cmd := exec.Command("git", "clone", "--quiet", "--depth", "1", "--branch", ref.Ref, "--", "https://"+src, dest)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("fetch pack %s@%s: %v: %s", src, ref.Ref, err, strings.TrimSpace(string(out)))
	}
	if err := os.WriteFile(filepath.Join(dest, ".rattle-complete"), nil, 0o644); err != nil {
		return "", err
	}
	return dest, nil
}

// LoadAll resolves and loads every configured pack plus extra local dirs.
// Actor names must be unique across packs.
func LoadAll(cfg *config.Config, extraDirs []string) ([]*Pack, error) {
	var dirs []string
	for _, ref := range cfg.Actors {
		d, err := Resolve(ref, cfg.Dir, cfg.Store.Cache)
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, d)
	}
	dirs = append(dirs, extraDirs...)
	if len(dirs) == 0 {
		return nil, errors.New("no actor packs configured (actors: in rattle.yaml or --actors)")
	}
	var packs []*Pack
	names := map[string]string{}
	for _, d := range dirs {
		p, err := LoadPack(d)
		if err != nil {
			return nil, err
		}
		for _, a := range p.Actors {
			if prev, dup := names[a.Name]; dup {
				return nil, fmt.Errorf("actor %s defined in both %s and %s", a.Name, prev, p.Dir)
			}
			names[a.Name] = p.Dir
		}
		packs = append(packs, p)
	}
	return packs, nil
}

func stripFrontMatter(s string) string {
	if !strings.HasPrefix(s, "---\n") {
		return strings.TrimSpace(s)
	}
	if end := strings.Index(s[4:], "\n---"); end >= 0 {
		rest := s[4+end+4:]
		return strings.TrimSpace(rest)
	}
	return strings.TrimSpace(s)
}
