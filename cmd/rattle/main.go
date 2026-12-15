// Command rattle is the Pogodyne exploratory test engine.
//
//	rattle init   [dir]                       write a rattle.yaml workspace
//	rattle run    [flags]                     explore the target with Actor packs
//	rattle replay [flags] <tape_id|finding>   re-execute a tape with zero LLM calls
//	rattle report [flags]                     findings, runs and interface coverage
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/pogodyne-systems/rattle/internal/actor"
	"github.com/pogodyne-systems/rattle/internal/budget"
	"github.com/pogodyne-systems/rattle/internal/config"
	"github.com/pogodyne-systems/rattle/internal/db"
	"github.com/pogodyne-systems/rattle/internal/engine"
	"github.com/pogodyne-systems/rattle/internal/guard"
	"github.com/pogodyne-systems/rattle/internal/llm"
	"github.com/pogodyne-systems/rattle/internal/replay"
	"github.com/pogodyne-systems/rattle/internal/skill"
	"github.com/pogodyne-systems/rattle/internal/wire"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "0.1.0-dev"

const usage = `rattle — autonomous exploratory testing for embedded and connected systems

Usage:
  rattle init   [dir]
  rattle run    [-c rattle.yaml] [--actors DIR]... [--max-turns N] [--workers N] [--planner llm|simple] [--profile quiet|noisy|harsh] [--json]
  rattle replay [-c rattle.yaml] [--times N] [--target URL] [--preserve-timing] [--json] <tape_id|finding_id>
  rattle report [-c rattle.yaml] [--run RUN_ID] [--json]
  rattle version
`

func main() {
	log.SetFlags(log.Ltime)
	log.SetPrefix("rattle ")
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "init":
		err = cmdInit(os.Args[2:])
	case "run":
		err = cmdRun(ctx, os.Args[2:], os.Stdout)
	case "replay":
		err = cmdReplay(ctx, os.Args[2:], os.Stdout)
	case "report":
		err = cmdReport(ctx, os.Args[2:], os.Stdout)
	case "version", "--version", "-v":
		fmt.Println("rattle", Version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "rattle:", err)
		os.Exit(1)
	}
}

// parse lets flags appear before or after positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	force := fs.Bool("force", false, "overwrite an existing rattle.yaml")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	dir := "."
	if len(pos) > 0 {
		dir = pos[0]
	}
	if err := os.MkdirAll(filepath.Join(dir, ".rattle", "tapes"), 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, "rattle.yaml")
	if _, err := os.Stat(path); err == nil && !*force {
		return fmt.Errorf("%s exists (use --force to overwrite)", path)
	}
	if err := os.WriteFile(path, []byte(config.Template), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", path)
	return nil
}

func loadConfig(path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

var profileRank = map[string]int{"quiet": 0, "noisy": 1, "harsh": 2}

func newID(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + time.Now().UTC().Format("20060102T150405") + "_" + hex.EncodeToString(b)
}

func cmdRun(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfgPath := fs.String("c", "rattle.yaml", "config file")
	var actorDirs multi
	fs.Var(&actorDirs, "actors", "extra actor pack directory (repeatable)")
	maxTurns := fs.Int("max-turns", 0, "override budget.max_turns")
	workers := fs.Int("workers", 0, "override engine.workers")
	planner := fs.String("planner", "", "override engine.planner (llm|simple)")
	profile := fs.String("profile", "", "override guard.profile (quiet|noisy|harsh)")
	asJSON := fs.Bool("json", false, "print the run summary as JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if *maxTurns > 0 {
		cfg.Budget.MaxTurns = *maxTurns
		if cfg.Budget.IntentMaxTurns > *maxTurns {
			cfg.Budget.IntentMaxTurns = *maxTurns
		}
	}
	if *workers > 0 {
		cfg.Engine.Workers = *workers
	}
	if *planner != "" {
		cfg.Engine.Planner = *planner
	}
	if *profile != "" {
		cfg.Guard.Profile = *profile
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	var extra []string
	for _, d := range actorDirs {
		abs, err := filepath.Abs(d)
		if err != nil {
			return err
		}
		extra = append(extra, abs)
	}
	if len(extra) > 0 {
		cfg.Actors = nil // --actors replaces the configured packs
	}
	packs, err := skill.LoadAll(cfg, extra)
	if err != nil {
		return err
	}
	var actors []*skill.Actor
	byName := map[string]*skill.Actor{}
	for _, p := range packs {
		for _, a := range p.Actors {
			if a.Profile != "" && profileRank[a.Profile] > profileRank[cfg.Guard.Profile] {
				return fmt.Errorf("actor %s needs guard profile %s or harsher; current profile is %s", a.Name, a.Profile, cfg.Guard.Profile)
			}
			actors = append(actors, a)
			byName[a.Name] = a
		}
	}

	client, err := llm.FromEnv(cfg.LLM.Provider, cfg.LLM.Model, cfg.LLM.BaseURL, cfg.LLM.APIKeyEnv)
	if err != nil {
		return fmt.Errorf("%w (check llm.model and the %s environment variable)", err, cfg.LLM.APIKeyEnv)
	}
	return runWith(ctx, cfg, actors, byName, &llm.Counting{Inner: client}, *asJSON, out)
}

// runWith is the testable body of `rattle run`.
func runWith(ctx context.Context, cfg *config.Config, actors []*skill.Actor, byName map[string]*skill.Actor, client *llm.Counting, asJSON bool, out io.Writer) error {
	store, err := db.Open(cfg.Path(cfg.Store.DB))
	if err != nil {
		return err
	}
	defer store.Close()
	runID := newID("run_")
	cfgJSON, _ := json.Marshal(cfg)
	if err := store.StartRun(ctx, runID, string(cfgJSON)); err != nil {
		return err
	}
	task := budget.NewTask(cfg.Budget.MaxTurns, cfg.Budget.MaxTokens, cfg.Budget.WrapUpReserve)
	g := guard.New(cfg.Guard)
	adapter := wire.NewHTTPAdapter(time.Duration(cfg.Target.TimeoutMS) * time.Millisecond)
	logf := log.Printf
	if asJSON {
		logf = func(string, ...any) {}
	}
	w := &actor.Worker{Store: store, LLM: client, Guard: g, Adapter: adapter, Task: task, Boundary: actor.NewBoundary(),
		Target: cfg.Target, Budget: cfg.Budget, TapesDir: cfg.Path(cfg.Store.Tapes), RunID: runID, Actors: byName,
		MaxOut: cfg.LLM.MaxTokens, Logf: logf}
	if err := w.SetupGraph(ctx); err != nil {
		return err
	}
	var planner actor.Planner = &actor.SimplePlanner{}
	if cfg.Engine.Planner == "llm" {
		planner = &actor.LLMPlanner{LLM: client, Task: task, MaxTokens: cfg.LLM.MaxTokens}
	}
	eng := &engine.Engine{Store: store, Planner: planner, Worker: w, Task: task, Workers: cfg.Engine.Workers,
		RunID: runID, Target: cfg.Target.Name, Actors: actors, Logf: logf}
	logf("run %s: target %s (%s), %d actor(s), profile %s, budget %d turns", runID, cfg.Target.Name, cfg.Target.BaseURL, len(actors), g.Profile().Name, cfg.Budget.MaxTurns)
	sum, runErr := eng.Run(ctx)
	status := "done"
	if runErr != nil {
		status = "error"
	} else if sum.StopReason == "canceled" {
		status = "canceled"
	}
	u := task.Usage()
	_ = store.EndRun(context.WithoutCancel(ctx), runID, status, u.Turns, u.Tokens)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(struct {
			engine.Summary
			LLMCalls int `json:"llm_calls"`
		}{sum, client.Calls()}); err != nil {
			return err
		}
		return runErr
	}
	fmt.Fprintf(out, "\nrun %s finished (%s): %d intent(s), %d LLM call(s), %s, %d quiet skip(s)\n", runID, sum.StopReason, len(sum.Intents), client.Calls(), u, sum.QuietSkips)
	if len(sum.Findings) == 0 {
		fmt.Fprintln(out, "no findings")
	} else {
		printFindings(out, sum.Findings)
		fmt.Fprintf(out, "\nreproduce offline: rattle replay --times 2 %s\n", sum.Findings[0].WireTapeID)
	}
	return runErr
}

func printFindings(out io.Writer, fs []db.Finding) {
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "FINDING\tSEVERITY\tSTATUS\tINVARIANT\tWIRE_TAPE_ID\tSEQ\tTITLE")
	for _, f := range fs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", f.ID, f.Severity, f.Status, f.InvariantID, f.WireTapeID, f.ExchangeSeq, f.Title)
	}
	tw.Flush()
}

func cmdReplay(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	cfgPath := fs.String("c", "rattle.yaml", "config file")
	times := fs.Int("times", 1, "replay the tape this many times in a row")
	target := fs.String("target", "", "override the recorded base URL (must be in guard.allow_hosts)")
	timing := fs.Bool("preserve-timing", false, "honour recorded gaps between exchanges")
	asJSON := fs.Bool("json", false, "print results as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("replay needs exactly one <tape_id|finding_id>")
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	store, err := db.Open(cfg.Path(cfg.Store.DB))
	if err != nil {
		return err
	}
	defer store.Close()
	results, err := replayWith(ctx, cfg, store, pos[0], *target, *timing, *times)
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if e := enc.Encode(results); e != nil {
			return e
		}
		return err
	}
	for i, r := range results {
		fmt.Fprintf(out, "replay %d/%d of %s against %s: %d exchange(s), %d LLM call(s), %s\n", i+1, *times, r.TapeID, r.BaseURL, r.Exchanges, r.LLMCalls, r.Duration.Round(time.Millisecond))
		if len(r.Findings) == 0 {
			fmt.Fprintln(out, "  (no findings reference this tape)")
		}
		for _, f := range r.Findings {
			label := map[replay.Verdict]string{replay.StillReproducible: "STILL REPRODUCIBLE", replay.Fixed: "FIXED", replay.Inconclusive: "INCONCLUSIVE"}[f.Verdict]
			fmt.Fprintf(out, "  %-18s %s  %s (invariant %s @ seq %d, status %d)", label, f.FindingID, f.Title, f.InvariantID, f.ExchangeSeq, f.Status)
			if len(f.Reasons) > 0 {
				fmt.Fprintf(out, " — %s", strings.Join(f.Reasons, "; "))
			}
			if f.Error != "" {
				fmt.Fprintf(out, " — %s", f.Error)
			}
			fmt.Fprintln(out)
		}
	}
	return err
}

// replayWith resolves a tape or finding id and replays it n times.
func replayWith(ctx context.Context, cfg *config.Config, store *db.Store, id, target string, timing bool, n int) ([]replay.Result, error) {
	tapeID := id
	if strings.HasPrefix(id, "f_") {
		f, err := store.Finding(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("finding %s: %w", id, err)
		}
		tapeID = f.WireTapeID
	}
	r := &replay.Replayer{Store: store, TapesDir: cfg.Path(cfg.Store.Tapes),
		Adapter: wire.NewHTTPAdapter(time.Duration(cfg.Target.TimeoutMS) * time.Millisecond),
		Guard:   guard.New(cfg.Guard), BaseURL: target, PreserveTiming: timing}
	if n < 1 {
		n = 1
	}
	var out []replay.Result
	for i := 0; i < n; i++ {
		res, err := r.Replay(ctx, tapeID)
		if err != nil {
			return out, err
		}
		out = append(out, res)
	}
	return out, nil
}

func cmdReport(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	cfgPath := fs.String("c", "rattle.yaml", "config file")
	runID := fs.String("run", "", "only findings from this run")
	asJSON := fs.Bool("json", false, "print as JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	store, err := db.Open(cfg.Path(cfg.Store.DB))
	if err != nil {
		return err
	}
	defer store.Close()
	runs, err := store.Runs(ctx, 10)
	if err != nil {
		return err
	}
	findings, err := store.Findings(ctx, *runID, "")
	if err != nil {
		return err
	}
	cov, err := store.Coverage(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"runs": runs, "findings": findings, "coverage": cov})
	}
	fmt.Fprintln(out, "## Runs")
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN\tSTATUS\tTURNS\tTOKENS\tSTARTED")
	for _, r := range runs {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\n", r.ID, r.Status, r.Turns, r.Tokens, r.StartedAt)
	}
	tw.Flush()
	fmt.Fprintln(out, "\n## Findings")
	if len(findings) == 0 {
		fmt.Fprintln(out, "none")
	} else {
		printFindings(out, findings)
	}
	fmt.Fprintln(out, "\n## Interface coverage (exploration anchors per System Graph node)")
	tw = tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tNODE\tANCHORS")
	for _, n := range cov {
		fmt.Fprintf(tw, "%s\t%s\t%d\n", n.Kind, n.Key, n.Hits)
	}
	return tw.Flush()
}
