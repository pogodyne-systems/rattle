// Package config loads and validates a rattle.yaml workspace file.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the top-level rattle.yaml document.
type Config struct {
	Target Target     `yaml:"target"`
	Guard  Guard      `yaml:"guard"`
	Budget Budget     `yaml:"budget"`
	LLM    LLM        `yaml:"llm"`
	Engine Engine     `yaml:"engine"`
	Store  Store      `yaml:"store"`
	Actors []ActorRef `yaml:"actors"`

	// Dir is the directory containing the config file; relative paths resolve against it.
	Dir string `yaml:"-"`
}

// Target describes the system under test.
type Target struct {
	Name      string   `yaml:"name"`
	BaseURL   string   `yaml:"base_url"`
	TimeoutMS int      `yaml:"timeout_ms"`
	Reset     *Request `yaml:"reset"` // sent at the start of every tape so replays start from a known state
	Probe     *Request `yaml:"probe"` // optional state probe the Actor can be pointed at
}

// Request is a fixed HTTP request (method + path + optional body).
type Request struct {
	Method string `yaml:"method"`
	Path   string `yaml:"path"`
	Body   string `yaml:"body"`
}

// Guard configures the PreToolUse safety guard.
type Guard struct {
	Profile         string   `yaml:"profile"` // quiet | noisy | harsh
	AllowHosts      []string `yaml:"allow_hosts"`
	AllowMethods    []string `yaml:"allow_methods"`
	AllowPathPrefix []string `yaml:"allow_path_prefixes"`
	DenyPathPrefix  []string `yaml:"deny_path_prefixes"`
	MaxBodyBytes    int      `yaml:"max_body_bytes"`
	MinIntervalMS   int      `yaml:"min_interval_ms"`
}

// Budget holds hard task-wide and per-intent caps.
type Budget struct {
	MaxTurns        int     `yaml:"max_turns"`
	MaxTokens       int     `yaml:"max_tokens"`
	IntentMaxTurns  int     `yaml:"intent_max_turns"`
	IntentMaxTokens int     `yaml:"intent_max_tokens"`
	WrapUpReserve   float64 `yaml:"wrapup_reserve"` // fraction of the task budget held back for wrap-up
}

// LLM selects the tool-calling backend.
type LLM struct {
	Provider  string `yaml:"provider"` // anthropic | openai | ollama
	Model     string `yaml:"model"`
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
	MaxTokens int    `yaml:"max_tokens"` // per-response output cap
}

// Engine tunes the planner/worker loop.
type Engine struct {
	Workers int    `yaml:"workers"`
	Planner string `yaml:"planner"` // llm | simple
}

// Store sets where the graph DB and tapes live.
type Store struct {
	DB    string `yaml:"db"`
	Tapes string `yaml:"tapes"`
	Cache string `yaml:"cache"` // pack cache for git-sourced packs
}

// ActorRef points at a domain pack: a local path or a git source with a ref.
type ActorRef struct {
	Source string `yaml:"source"`
	Ref    string `yaml:"ref"`
}

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	c.Dir = filepath.Dir(abs)
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// ApplyDefaults fills unset fields.
func (c *Config) ApplyDefaults() {
	if c.Target.Name == "" {
		c.Target.Name = "target"
	}
	if c.Target.TimeoutMS == 0 {
		c.Target.TimeoutMS = 10000
	}
	if c.Guard.Profile == "" {
		c.Guard.Profile = "noisy"
	}
	if len(c.Guard.AllowMethods) == 0 {
		c.Guard.AllowMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}
	}
	if len(c.Guard.AllowPathPrefix) == 0 {
		c.Guard.AllowPathPrefix = []string{"/"}
	}
	if len(c.Guard.AllowHosts) == 0 && c.Target.BaseURL != "" {
		if u, err := url.Parse(c.Target.BaseURL); err == nil {
			c.Guard.AllowHosts = []string{u.Host}
		}
	}
	if c.Guard.MaxBodyBytes == 0 {
		c.Guard.MaxBodyBytes = 4 << 20
	}
	if c.Budget.MaxTurns == 0 {
		c.Budget.MaxTurns = 15
	}
	if c.Budget.MaxTokens == 0 {
		c.Budget.MaxTokens = 400_000
	}
	if c.Budget.IntentMaxTurns == 0 {
		c.Budget.IntentMaxTurns = c.Budget.MaxTurns
	}
	if c.Budget.IntentMaxTokens == 0 {
		c.Budget.IntentMaxTokens = c.Budget.MaxTokens
	}
	if c.Budget.WrapUpReserve == 0 {
		c.Budget.WrapUpReserve = 0.2
	}
	if c.LLM.Provider == "" {
		c.LLM.Provider = "anthropic"
	}
	if c.LLM.APIKeyEnv == "" {
		switch c.LLM.Provider {
		case "anthropic":
			c.LLM.APIKeyEnv = "ANTHROPIC_API_KEY"
		case "openai":
			c.LLM.APIKeyEnv = "OPENAI_API_KEY"
		}
	}
	if c.LLM.MaxTokens == 0 {
		c.LLM.MaxTokens = 4096
	}
	if c.Engine.Workers == 0 {
		c.Engine.Workers = 1
	}
	if c.Engine.Planner == "" {
		c.Engine.Planner = "llm"
	}
	if c.Store.DB == "" {
		c.Store.DB = ".rattle/rattle.db"
	}
	if c.Store.Tapes == "" {
		c.Store.Tapes = ".rattle/tapes"
	}
	if c.Store.Cache == "" {
		if d, err := os.UserCacheDir(); err == nil {
			c.Store.Cache = filepath.Join(d, "rattle", "packs")
		} else {
			c.Store.Cache = ".rattle/packs"
		}
	}
}

// Validate checks required fields and enumerations.
func (c *Config) Validate() error {
	var errs []error
	if c.Target.BaseURL == "" {
		errs = append(errs, errors.New("target.base_url is required"))
	} else if u, err := url.Parse(c.Target.BaseURL); err != nil || u.Scheme == "" || u.Host == "" {
		errs = append(errs, fmt.Errorf("target.base_url %q is not an absolute URL", c.Target.BaseURL))
	}
	switch c.Guard.Profile {
	case "quiet", "noisy", "harsh":
	default:
		errs = append(errs, fmt.Errorf("guard.profile %q: want quiet, noisy or harsh", c.Guard.Profile))
	}
	switch c.LLM.Provider {
	case "anthropic", "openai", "ollama":
	default:
		errs = append(errs, fmt.Errorf("llm.provider %q: want anthropic, openai or ollama", c.LLM.Provider))
	}
	switch c.Engine.Planner {
	case "llm", "simple":
	default:
		errs = append(errs, fmt.Errorf("engine.planner %q: want llm or simple", c.Engine.Planner))
	}
	if c.Budget.WrapUpReserve < 0 || c.Budget.WrapUpReserve >= 1 {
		errs = append(errs, errors.New("budget.wrapup_reserve must be in [0,1)"))
	}
	if c.Engine.Workers < 1 {
		errs = append(errs, errors.New("engine.workers must be >= 1"))
	}
	for i, a := range c.Actors {
		if strings.TrimSpace(a.Source) == "" {
			errs = append(errs, fmt.Errorf("actors[%d].source is required", i))
		}
	}
	return errors.Join(errs...)
}

// Path resolves p against the config directory.
func (c *Config) Path(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.Dir, p)
}

// Template is written by `rattle init`.
const Template = `# rattle workspace
target:
  name: mock-ota
  base_url: http://127.0.0.1:8088
  timeout_ms: 10000
  reset: { method: POST, path: /reset }   # sent at the start of every tape
  probe: { method: GET, path: /status }

guard:
  profile: noisy            # quiet | noisy | harsh
  allow_hosts: [127.0.0.1:8088]
  allow_methods: [GET, HEAD, POST, PUT]
  allow_path_prefixes: [/]
  deny_path_prefixes: []
  max_body_bytes: 4194304
  min_interval_ms: 0

budget:
  max_turns: 15
  max_tokens: 400000
  intent_max_turns: 12
  intent_max_tokens: 200000
  wrapup_reserve: 0.2

llm:
  provider: anthropic       # anthropic | openai | ollama
  model: claude-sonnet-5-5
  # base_url: http://localhost:11434/v1   # ollama
  # api_key_env: ANTHROPIC_API_KEY

engine:
  workers: 1
  planner: llm              # llm | simple (simple dispatches actor goals in order, no planner LLM calls)

store:
  db: .rattle/rattle.db
  tapes: .rattle/tapes

actors:
  - source: ../rattle-pack-ota            # local override during development
  # - source: github.com/pogodyne-systems/rattle-pack-ota
  #   ref: v0.1.0
`
