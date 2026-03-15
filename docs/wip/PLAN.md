# ck-train — Project Plan

This document holds the current project plan and serves as a handover reference for future work.

## Goal

`ck-train` is a local Kubernetes exam trainer for CKA and CKAD.

Users work against a real cluster (e.g. kind). The application provides tasks, prepares an initial cluster state, verifies the target state, reveals hints incrementally, and can show a reference solution.

## Product Vision

- real cluster tasks instead of knowledge quizzes
- focus on local usage
- kind as the first target cluster
- new challenges should be added primarily as data, not code
- Go as the core language for backend, verification, and Kubernetes integration

## Current State

The current MVP baseline is in place:

- Go web server at `cmd/ck-train`
- challenge loader for YAML-based tasks
- setup and reset logic via `kubectl`
- verifier using `client-go` dynamic client
- local progress persistence in JSON
- simple web interface with HTML templates
- devcontainer for local development on macOS with Docker Desktop
- first example challenge `basic-workload`

## Current Architecture

### Main Modules

- `cmd/ck-train/main.go`
  - Starts the local HTTP server.

- `internal/app/server.go`
  - Renders the UI.
  - Exposes endpoints for start, reset, verification, hints, and solution.

- `internal/challenges/types.go`
  - Defines the challenge schema.

- `internal/challenges/loader.go`
  - Loads challenges from the file system and validates them.

- `internal/kube/runner.go`
  - Performs setup and reset via `kubectl apply/delete`.

- `internal/kube/verifier.go`
  - Checks cluster state using declarative checks.

- `internal/progress/store.go`
  - Persists learning progress locally in `.ck-train-progress.json`.

- `challenges/`
  - Contains the task-specific catalogue.

## Challenge Principle

Each task lives in its own directory and consists of:

- `challenge.yaml`
- `setup/`
- `hints/`
- `solution/`

A challenge describes:

- metadata: ID, title, difficulty, tags
- task description
- setup files
- reset files
- hints in multiple levels
- reference solution
- verification rules

Planned extension for challenge content:

- localizable fields with an extensible locale model (initial minimum: German (`de`) and English (`en`))
- explicit fallback language when a translation is missing: always English (`en`)

## Existing Check Types

- `resource_exists`
- `field_equals`
- `container_image`
- `deployment_available`
- `service_port`

## Next Steps

### Phase 1: Extend the Verifier

Add more check types:

- Pod Ready
- ConfigMap key present
- Secret key present
- Service selector validation
- Ingress backend check
- Probe configuration check
- RBAC `can-i` rules
- Namespace-scoped command checks (only if needed)

Goal: support more real CKA and CKAD tasks without per-challenge custom code.

### Phase 2: Expand the Challenge Catalogue

Next meaningful tasks:

1. Fix a broken Deployment
2. Mount a ConfigMap into a Pod
3. Use a Secret as an environment variable
4. Set Readiness and Liveness probes
5. Fix Service and selector mismatches
6. Define RBAC for a ServiceAccount
7. Route an Ingress correctly to a Service
8. Troubleshooting task with a broken image or wrong port

### Phase 3: Improve UX

- Filter challenge list by tags and difficulty
- Better visualisation of status and last verification results
- Clearer start and reset messages
- Progressive hint unlock
- Optional step-by-step solution with reference manifest

### Phase 4: Multilingual Challenges (DE/EN)

Objective:

- challenges should be available in German and English first, and be extendable to additional languages without duplicating setup, reset, solution, or verification logic

Scope:

- make user-facing challenge texts localizable: title, description, hint texts, and optional solution explanation text
- keep technical parts language-neutral: manifests, checks, IDs, and file paths

Proposed schema direction:

- support language maps in `challenge.yaml`, e.g. `titleI18n`, `descriptionI18n`
- support localized hints, e.g. `hints[].textI18n`
- define app-level locale settings:
  - `defaultLocale` (initially `en`, may be changed later)
  - `fallbackLocale` (fixed to `en`)
  - `requiredLocales` (must always include `en`; initially `en`, `de`)
  - optional `enabledLocales` list for future additions (e.g. `fr`, `es`)
- initial language resolution should use browser preference (`Accept-Language`) when supported by `enabledLocales`
- allow UI language selection from configured enabled locales (initially `en`/`de`), with manual user selection taking precedence over browser preference
- fallback order: selected locale -> configured `defaultLocale` (if available) -> English (`en`, guaranteed to exist)

Locale resolution order (authoritative):

1. explicit request locale (e.g. query parameter `?lang=de`) if valid and enabled
2. persisted user locale (cookie/session) if valid and enabled
  - source: dedicated cookie (e.g. `cktrain_lang`) or server-side session
3. browser locale from `Accept-Language` if valid and enabled
4. configured `defaultLocale` if enabled
5. English (`en`) as hard fallback

Implementation steps:

1. Extend challenge types in `internal/challenges/types.go` with optional i18n fields.
2. Update loader validation in `internal/challenges/loader.go` to enforce configured `requiredLocales` (initially `en` and `de`) for new multilingual challenges.
3. Keep backward compatibility for existing single-language challenges by mapping old fields to English (`en`) at load time.
4. Expose selected locale in HTTP handlers and templates (`internal/app/server.go`, `internal/app/templates/`).
5. Implement locale negotiation in handlers: `Accept-Language` for first visit, then persist explicit user choice in cookie or session (e.g. `cktrain_lang`) as override.
6. Render localized title/description/hints in UI and provide a visible language switch control.
7. Add tests for loader fallback behavior, full locale resolution order, browser-locale negotiation, and user-override precedence.
8. Migrate existing challenge `basic-workload` to bilingual content as reference.

Acceptance criteria:

- switching UI language updates challenge text immediately without reapplying manifests
- verifier behavior is unchanged across languages
- old single-language challenge files continue to load
- adding a third language should require only content/config updates, not verifier or runner code changes
- every multilingual challenge includes an English (`en`) translation for all required user-facing fields
- users with a German browser receive German content automatically when `de` is available
- users can always switch language manually in the UI, and this choice overrides browser preference
- locale selection follows the defined priority matrix (request -> persisted choice -> browser -> default -> `en`)
- the manually selected locale is persisted (cookie or session) and reused on subsequent visits

### Phase 5: Cluster Management Enhancements

Implemented in this branch:

- kind cluster status endpoint and UI integration
- create/delete kind cluster endpoints and UI actions

Remaining follow-ups:

- richer health and readiness details in the UI
- explicit warnings for wrong kubeconfig context
- clearer UX guidance when cluster tools are missing

## Known Limitations

- only one example challenge
- cluster management exists, but health diagnostics and guidance are still basic
- no real import or export of challenge packages yet
- current verifier covers basic cases only

## Local Development on macOS

Recommended workflow:

1. Start Docker Desktop
2. Open the repo in VS Code inside the devcontainer
3. `kind create cluster --name ck-train-kind`
4. `go run ./cmd/ck-train`
5. Test the application at `http://localhost:8080`

## Session Handover

To pick up work in a new session:

1. `go mod tidy`
2. `go build ./...`
3. `go run ./cmd/ck-train`
4. Test the example challenge against a running kind cluster
5. Then extend the verifier with new check types

Suggested prompt for the next session:

> Read `docs/wip/PLAN.md` and `README.md` and continue Phase 1. Start with new check types for Pod Ready, ConfigMap, and RBAC.