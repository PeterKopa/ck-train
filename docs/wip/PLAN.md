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

### Phase 4: Optional Cluster Management

Later:

- Create kind cluster from within the app
- Show cluster health in the UI
- Validate kubeconfig context
- Warn on wrong cluster context

## Known Limitations

- only one example challenge
- no automatic cluster management yet
- no real import or export of challenge packages yet
- current verifier covers basic cases only

## Local Development on macOS

Recommended workflow:

1. Start Docker Desktop
2. Open the repo in VS Code inside the devcontainer
3. `kind create cluster --name ck-train`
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