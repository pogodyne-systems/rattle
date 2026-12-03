# CLAUDE.md

Rattle is the exploratory test engine of Pogodyne Systems: a single Go binary that sends LLM-driven
Actors against a target and records every failure as a wire tape that replays without an LLM.
Go 1.26, SQLite via `modernc.org/sqlite` (pure Go, no cgo).

## Commands

```bash
go build -o rattle ./cmd/rattle
go vet ./...
go test ./...
go test -race ./...
go run ./examples/mock-ota            # buggy OTA target on 127.0.0.1:8088 (-fixed for corrected firmware)
```

## Layout

- `cmd/rattle`: CLI (`init`, `run`, `replay`, `report`); `e2e_test.go` is the v0.1 validation gate
- `internal/config`: rattle.yaml schema, defaults, validation
- `internal/budget`: task and intent turn/token caps, wrap-up reserve
- `internal/invariant`: declarative checks over one exchange
- `internal/db`: SQLite dual graph (system/exploration nodes, anchors, wire events, findings, traces)
- `internal/wire`: JSONL tapes, HTTP adapter, mutations, paced delivery
- `internal/guard`: allow-lists and quiet/noisy/harsh fault profiles
- `internal/replay`: zero-LLM tape replay
- `internal/llm`: Anthropic, OpenAI, Ollama clients; `Fake` for tests
- `internal/skill`: pack/actor loader (`pack.yaml`, `actor.yaml`, `SKILL.md`, `invariants.yaml`)
- `internal/actor`: planners, worker tools, nonce boundary
- `internal/engine`: planner/worker loop with quiet mode
- `examples/`: mock OTA target, `rattle-pack-ota`, example `rattle.yaml`

## Rules that must hold

- `internal/replay` never imports `internal/llm`. Replay is deterministic and model-free.
- Every outbound request passes `guard.Check` before it reaches `wire`, in both runs and replays.
- Every byte the target sends back reaches a model only through `Boundary.Wrap`.
- A finding is accepted only when its invariant is violated on a recorded exchange in scope (`applies_to`).
- Tapes store the exact bytes sent, so a replay never re-derives a mutation.
- DB migrations are append-only: add a new entry to `migrations`, never edit an old one.
- Tests use `llm.Fake` and `otasim`; no test calls a real model or network host.

## Git

- Conventional Commits without scope: `type: summary`, imperative, lowercase, no trailing period.
  Types: `feat`, `fix`, `refactor`, `test`, `docs`, `chore`, `ci`, `perf`.
- Atomic commits: one concern each, and `go vet ./... && go test ./...` passes at every commit.
- Branches: `type/short-topic` (e.g. `feat/serial-adapter`, `fix/replay-timeout`).
- PR title follows the commit format. PR body, kept short and plain:

  ```
  ## Summary
  ## Key Changes
  ## Testing
  ```
