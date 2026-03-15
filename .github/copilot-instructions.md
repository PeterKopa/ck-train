# GitHub Copilot Instructions

## Project Overview

`ck-train` is a local Kubernetes exam trainer (CKA/CKAD) written in Go.
Users work against a real kind cluster. Challenges are loaded from YAML files — no code change is required to add new tasks.

## Where Things Are

| Area | Path |
|------|------|
| Entry point | `cmd/ck-train/main.go` |
| HTTP server & routes | `internal/app/server.go` |
| In-browser terminal (WebSocket + PTY) | `internal/app/terminal.go` |
| Cluster status handlers | `internal/app/cluster.go` |
| Challenge types (Go structs) | `internal/challenges/types.go` |
| Challenge loader | `internal/challenges/loader.go` |
| kubectl runner (setup/reset) | `internal/kube/runner.go` |
| Declarative verifier (client-go) | `internal/kube/verifier.go` |
| kind cluster lifecycle | `internal/kube/cluster_manager.go` |
| Progress persistence | `internal/progress/store.go` |
| HTML templates | `internal/app/templates/` |
| Static assets (CSS, xterm.js) | `internal/app/static/` |
| Challenge content packages | `challenges/` |
| Documentation | `docs/` |
| Work-in-progress plan | `docs/wip/PLAN.md` |

## Behaviour Rules

### Ask before assuming
If a request is ambiguous — e.g. it is unclear which file, which check type, or which part of the system is meant — **ask a clarifying question first** instead of guessing.

### Look it up, don't guess
Before answering a question about the codebase (types, routes, logic):
1. Read the relevant source file.
2. If an API or external library is involved, check the official documentation or source.
Never state implementation details from memory alone when the code is available to read.

### Minimal changes
Only make changes that are explicitly requested.
- Do not refactor surrounding code.
- Do not add comments, docstrings, or error handling that were not asked for.
- Do not introduce new abstractions for a one-off change.

## Architecture in One Paragraph

The Go HTTP server (`internal/app`) loads challenges from `challenges/` on startup via the loader (`internal/challenges`). When a user starts a challenge the runner (`internal/kube/runner.go`) calls `kubectl apply`. Verification runs through a dynamic `client-go` client (`internal/kube/verifier.go`) that evaluates declarative checks defined in each `challenge.yaml`. Progress is written to a local JSON file. The in-browser terminal opens a WebSocket that spawns a sandboxed bash PTY.

## Key Conventions

- Challenge IDs are lowercase and hyphen-separated, matching their directory name under `challenges/`.
- All paths in `challenge.yaml` are relative to the challenge directory.
- Static assets and templates are embedded into the binary at build time (`//go:embed`).
- The kind cluster name defaults to `ck-train-kind` and is controlled via `$CKTRAIN_KIND_CLUSTER`.

## Language Conventions

- Use the user's preferred language in chat responses.
- Use English for code, code comments, documentation updates, commit messages, pull request content, issue content, and other GitHub-facing text unless the user explicitly asks otherwise.

## Documentation State Rules

- `docs/` describes the current implemented state (Ist-Zustand).
- `docs/wip/` describes planned or target changes that may not be implemented yet (Soll-/Zielzustand).
- When both differ, treat `docs/` as source of truth for current behavior and `docs/wip/` as roadmap intent.
- If implementation changes behavior, API, schema, or UX flows, update the corresponding `docs/` pages in the same change.
- If roadmap decisions or planned target behavior change, update `docs/wip/` in the same change.
- Before finishing work, verify that code changes and documentation are consistent.
