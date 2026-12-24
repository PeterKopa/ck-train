# Development Guide

This guide covers everything you need to get `ck-train` running locally,
understand the development workflow, and contribute new features or challenges.

---

## Prerequisites

| Tool | Purpose |
|------|---------|
| VS Code | Editor (Dev Containers extension required) |
| Docker Desktop | Provides the container runtime |
| Go 1.27.5+ | Available inside the devcontainer |
| `kubectl` | Available inside the devcontainer |
| `kind` | Available inside the devcontainer |
| `tilt` | Available inside the devcontainer |
| `arbitre` | Actions workflow linter; installed in the devcontainer via mise from `mise.toml` (`github:jdx/arbitre` pinned `3.1.0`) |

You do **not** need to install Go, kubectl, kind, or tilt on your host machine —
everything runs inside the devcontainer.

---

## Getting Started

### 1. Open in Dev Container

1. Install the [Dev Containers](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-containers)
   extension in VS Code.
2. Clone the repository and open it in VS Code.
3. When prompted, click **Reopen in Container** (or run `Dev Containers: Reopen in Container` from the Command Palette).

The devcontainer uses docker-in-docker, so the kind cluster runs fully inside
the container and is isolated from the host.

### 2. Create the kind Cluster

```bash
make kind-create
```

This creates a cluster named `ck-train-kind` (or the value of
`$CKTRAIN_KIND_CLUSTER`).

### 3. Start the Application

**Preferred — via Tilt (hot-reload, dependency tracking):**

```bash
tilt up
```

The app is available at [http://localhost:8080](http://localhost:8080).

**Alternative — plain Go:**

```bash
make run
# or
go run ./cmd/ck-train
```

---

## Tilt Workflow

Tilt is the primary development controller. The `Tiltfile` defines the
following resources:

| Resource | Trigger | Description |
|----------|---------|-------------|
| `cluster-health` | auto on start | Verifies context, API, and node readiness |
| `ck-train-server` | file change | Runs the server; depends on `cluster-health` |
| `cluster-info` | manual | `kubectl cluster-info` |
| `kind-create` | manual | Creates the kind cluster |
| `kind-delete` | manual | Deletes the kind cluster |
| `kubectl-get-nodes` | manual | `kubectl get nodes -o wide` |
| `checks` | manual | Runs linting and tests |
| `integration-tests` | manual | Runs `make test-integration` after `cluster-health` succeeds |

The server restarts automatically when Go source files, templates, challenge
files, or `go.mod` change.

---

## Makefile Targets

```bash
make run            # Start the server
make test           # Run the cluster-free Go suite
make test-integration # Run basic-workload on the devcontainer kind cluster
make check          # Lint + test + vulnerability check
make cluster-info   # kubectl cluster-info
make get-nodes      # kubectl get nodes -o wide
make kind-create    # Create the kind cluster
make kind-delete    # Delete the kind cluster
make cluster-health # Full health check (context, API, node readiness)
make tilt-up        # Start Tilt
```

The cluster name defaults to `<repo-directory>-kind` and can be overridden:

```bash
make kind-create CKTRAIN_KIND_CLUSTER=my-cluster
```

---

## Running Tests

Run the cluster-free suite with either command.

```bash
make test
go test ./...
```

The tests in `internal/app/terminal_test.go` and
`internal/app/terminal_security_test.go` cover the WebSocket terminal sandbox
(origin validation, path escaping, etc.) and do not require a running cluster.
The sandbox integration tests skip automatically when required local binaries
such as `kubectl` or a supported editor are not installed.

### Live challenge test

In the running devcontainer, check `kubectl config current-context` against
`kind-<repo-directory>-kind` (or `kind-$CKTRAIN_KIND_CLUSTER` for a custom cluster).
Run `make test-integration` from the repository root, then manually trigger
`integration-tests` in Tilt to repeat the run. Each invocation runs from scratch.
The live test runs only on request, separately from `make check`.

The command pins the context, checks API and node readiness and creates a fresh
`ck-train-test-*` namespace. It verifies the unsolved setup, applies the reference
solution and waits up to two minutes for all nine checks to pass. Failures include
the pending check IDs and details. The command deletes its namespace by UID even
on test failure. Confirm each log reports removal and check `kubectl get namespaces`
after both runs. The existing `exam-basic` exercise and saved progress stay untouched.

---

## Project Layout

```
ck-train/
├── cmd/ck-train/         # Binary entry point
│   └── main.go
├── internal/
│   ├── app/              # HTTP server, terminal WebSocket, cluster handlers
│   ├── challenges/       # Challenge model (types + loader)
│   ├── integration/      # Opt-in basic-workload test command
│   ├── kube/             # kubectl runner, verifier, cluster manager
│   └── progress/         # Local progress persistence
├── challenges/           # Challenge content packages
│   └── basic-workload/
├── docs/                 # This documentation
├── scripts/              # Helper scripts
├── Tiltfile              # Tilt configuration
├── Makefile              # CLI targets
├── mise.toml             # Tool pins (e.g. arbitre)
└── go.mod
```

---

## Adding a New Challenge

1. Create a new directory under `challenges/` with the challenge ID as the
   name (lowercase, hyphen-separated):

   ```
   challenges/my-new-challenge/
   ```

2. Add the required files:

   ```
   challenges/my-new-challenge/
   ├── challenge.yaml
   ├── setup/
   │   └── namespace.yaml
   ├── hints/
   │   ├── level1.md
   │   └── level2.md
   └── solution/
       └── solution.yaml
   ```

3. Write `challenge.yaml` following the schema in [docs/challenge-format.md](challenge-format.md).

4. Restart the server (or let Tilt pick up the change). The new challenge
   appears automatically in the list view.

No Go code changes are required to add a challenge.

---

## Extending the Verifier

To add a new check type:

1. Add any new fields to `Check` in [internal/challenges/types.go](../internal/challenges/types.go).
2. Add a new `case` in the `evaluate` switch in [internal/kube/verifier.go](../internal/kube/verifier.go).
3. Use the `check` in a `challenge.yaml` to exercise it.
4. Add a unit test if the logic is non-trivial.

---

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `CKTRAIN_KIND_CLUSTER` | `<repo-directory>-kind` | Kind cluster name used by Tilt, Make, and the app |

---

## Devcontainer Notes

- The Docker daemon runs **inside** the devcontainer (docker-in-docker).
  The host Docker socket is not mounted.
- Rebuilding the devcontainer deletes the kind cluster. Run `make kind-create`
  after each rebuild.
- Homebrew is available and can be used to install additional CLI tools.
- `kubectl`, `kind`, and `tilt` are installed during the image build via
  Homebrew, not in `postCreate`, so a rebuild keeps them up to date.
- mise installs the pinned `arbitre` version during the image build, and the
  mise shims directory is on `PATH`.
