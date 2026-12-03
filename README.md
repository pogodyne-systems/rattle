# rattle

Shake-testing a system until loose joints, bad states, and race conditions fall out.

Rattle is the exploratory engine of Pogodyne Systems: a single Go binary that deploys modular
Actors against devices, buses and APIs, and freezes every discovered failure into a zero-LLM
deterministic replay.

## How it works

- **Dual graph (embedded SQLite).** The System Graph maps what exists on the target
  (product → interface → endpoint). The Exploration Graph records what was tested
  (goal → intent → fact / finding) plus raw worker traces. Anchors link the two for coverage.
- **Event-driven engine.** One planner loop wakes on worker results and graph changes, keeps a
  durable todolist and dispatches scoped intents to N workers. Quiet mode skips planning while
  workers are busy and the graph fingerprint is unchanged.
- **Explore vs. replay.** Workers use an LLM and an Actor's `SKILL.md` to choose adversarial
  tactics. Every byte goes through the wire recorder onto a JSONL tape. A finding must name an
  invariant from the Actor's `invariants.yaml` and the exchange that violates it; Rattle checks
  that mechanically before accepting it. `rattle replay` re-sends the tape with no LLM and
  re-judges the invariant: **still reproducible** or **fixed**.
- **Guardrails.** Hard task and per-intent turn/token caps with a wrap-up reserve; target output
  wrapped in per-run `<untrusted_output_NONCE>` tags; a PreToolUse guard enforcing host
  allow-lists, method/path rules and `quiet` / `noisy` / `harsh` fault profiles.

## Layout

```
cmd/rattle/          CLI: init, run, replay, report
internal/budget      task + intent turn/token trackers
internal/skill       pack.yaml / actor.yaml / SKILL.md / invariants.yaml loader, pack resolution
internal/actor       Planner (llm | simple), Worker tools, nonce boundary
internal/engine      planner loop + worker pool
internal/db          SQLite dual-graph store, forward migrations
internal/guard       PreToolUse allow-list and fault profiles
internal/wire        wire recorder (JSONL tapes), HTTP/OTA adapter, body mutations, paced delivery
internal/replay      zero-LLM tape replayer
internal/invariant   declarative checks over one exchange
internal/llm         Anthropic / OpenAI / Ollama tool-calling client
examples/mock-ota    OTA target with seeded bugs (-fixed serves corrected firmware)
examples/rattle-pack-ota   Wave 1 pack: ota-corrupt-chunk
```

## Quick start

```bash
go build -o rattle ./cmd/rattle
go run ./examples/mock-ota &                      # buggy OTA target on 127.0.0.1:8088
export ANTHROPIC_API_KEY=...                      # or llm.provider: openai / ollama
./rattle run -c examples/rattle.yaml              # 15-turn budget
./rattle replay -c examples/rattle.yaml --times 2 <wire_tape_id>
./rattle report -c examples/rattle.yaml
```

Restart the target with `-fixed` and replay again: the same tapes classify as **fixed**.

Packs are listed in `rattle.yaml`. A local path is used as-is during development; a git source
with a `ref` is cloned once into the pack cache:

```yaml
actors:
  - source: ../rattle-pack-ota
  - source: github.com/pogodyne-systems/rattle-pack-ota
    ref: v0.1.0
```

## Tests

```bash
go test ./...
```

The end-to-end test (`cmd/rattle/e2e_test.go`) drives the full loop with a scripted model against
the mock target, checks that a wrongly attributed finding is rejected, replays every tape twice
with zero LLM calls, then replays against the fixed firmware and expects **fixed**.
