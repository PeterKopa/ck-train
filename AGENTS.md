# Repository Guidance

## Project Overview

`ck-train` is a local Kubernetes exam trainer (CKA/CKAD) written in Go.
Users work against a real kind cluster. Challenges are loaded from YAML files — no code change is required to add new tasks.

## Where Things Are

- Entry point: `cmd/ck-train/main.go`
- Packages: `internal/app/` (server, terminal, cluster, templates, static), `internal/challenges/` (types, loader), `internal/kube/` (runner, verifier, cluster manager), `internal/progress/` (store)
- Content and docs: `challenges/` and `docs/` — see `docs/architecture.md` for module details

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
- The kind cluster name defaults to `<repo-directory>-kind` (with fallback `ck-train-kind`) and is overridden via `$CKTRAIN_KIND_CLUSTER`.

## Testing Requirements

- Add automated tests for new features and regression tests for bug fixes where applicable.
- Include a GoDog E2E test for every new challenge scenario in the same change. Follow the [playability guide](docs/development.md#adding-a-new-challenge) and confirm both CLI and GUI pass with `make test-e2e`.
- Exercise each new Kubernetes verifier check through `Verify` using the shared `client-go/dynamic/fake` helpers, static RESTMapper and reusable fixtures in `internal/kube/verifier_verify_test.go`. Cover success, mismatches, missing resources and API errors.
- Keep `go test ./...` independent of a live cluster. Run live Kubernetes tests separately in the devcontainer.
- Run `go test ./...` before completing a change. Report the results and relevant coverage changes.

## Language Conventions

- Use the user's preferred language in chat responses.
- Use English for code, code comments, documentation updates, commit messages, pull request content, issue content, and other GitHub-facing text unless the user explicitly asks otherwise.
- Write commit subjects and pull request titles in the Conventional Commits format `type(scope): description`, for example `fix(challenges): accept challenge directories behind symlinks in path checks`. Pull request titles use the same format because a merged pull request lands on `main` as one commit titled after the pull request title. Details: [development guide](docs/development.md#commit-messages-and-pull-request-titles).
- Use positive, actionable language across written output (GitHub issues, pull request and commit text, documentation, plans, delegation prompts, agent instructions, reviews, and reports): state desired behavior, invariants, and next steps or escalation paths first; keep hard safety boundaries explicit; frame constraints positively where practical without weakening them; and avoid stacked prohibitions.

## Documentation State Rules

- Regular `docs/` pages describe the current implementation. [Architecture Decision Records](docs/adr/README.md) preserve the reasoning behind significant, settled software architecture decisions.
- During planning, assess architectural impact. Record qualifying decisions alongside the implementation. Keep routine changes, team workflows and agent configuration outside ADR scope.
- Plans and roadmap target state are tracked as GitHub issues, not in the repository.
- If implementation changes behavior, API, schema, or UX flows, update the corresponding `docs/` pages in the same change.
- Before finishing work, verify that code changes and documentation are consistent.

## OpenCode Workflow

Use OpenCode V2 only: configuration lives in `opencode.json`, agents in `.opencode/agents/`, using V2-native fields and syntax. The orchestrator owns tasks and delegates to `planner`, `implementer`, `tester`, and `reviewer`, and to `git-manager` for branch, commit, push, and pull request operations. Keep model/provider/variant selection outside the repository. Keep credentials and secrets out of the repository and git history. Plans are tracked as GitHub issues: planner drafts the plan, reviewer reviews it, and the orchestrator creates or updates the issue via `gh issue create`/`gh issue edit`. Reviewer also checks every implementation before the task is reported complete and may start `tester` for a verification run when current test evidence is missing. Every agent reports explicitly whether work was completed or what was omitted; the orchestrator reconciles gaps and tells the user when something cannot be implemented or planned. Apply the positive-language convention from Language Conventions to agent and delegation instructions.
