# ck-train

`ck-train` is a local Kubernetes exam trainer for CKA- and CKAD-style tasks. Instead of knowledge quizzes you get real cluster labs against a kind cluster. Each challenge has:

- an initial cluster state
- a task description
- multiple hints
- a reference solution
- declarative verification against the live cluster state

The focus is on extensibility: new challenges can be added as data packages without changing any Go code.

## Architecture

The application is intentionally Go-centric:

- `cmd/ck-train`: entry point for the local web server
- `internal/challenges`: loading and validating YAML-based challenge packages
- `internal/kube`: setup, reset, and verification logic against Kubernetes
- `internal/progress`: local progress persistence in JSON
- `challenges/`: challenge catalogue with setup, hints, and solution per challenge

The current MVP uses:

- Go for backend and web server
- HTML templates with minimal JavaScript instead of a Node frontend
- `kubectl` for setup and reset
- `client-go` for verification
- kind as the target cluster

## Dev Container (macOS)

The setup is designed for local development with VS Code on macOS.

Prerequisites:

1. Docker Desktop is installed and running.
2. VS Code has the Dev Containers extension.
3. The repository is opened inside a devcontainer.

The devcontainer is built from a custom two-stage Dockerfile based on `mcr.microsoft.com/devcontainers/base:bookworm`, pinned by digest to keep the base image consistent across rebuilds while apt packages, the Homebrew installer, and the `mise` formula follow their upstream sources. The `dev-base` stage installs the apt packages, Homebrew, `mise` through Homebrew, and Go via `mise`. The final stage starts `FROM dev-base` and installs the remaining tools.

Development tools are pinned in `mise.toml` and installed during the image build via `mise`, so a rebuild does not need to reinstall them in `postCreate`. This includes Go, `kubectl`, `kind`, `tilt`, `golangci-lint`, `govulncheck`, `act`, `helm`, `vim`, `jq`, `arbitre`, and Renovate (`npm:renovate` with its mise-managed Node runtime). The final stage links installed commands into `/usr/local/bin`, ahead of the mise shims on the image's default `PATH`. Interactive shells also initialize Homebrew, which prepends Homebrew's directories, while `/usr/local/bin` stays ahead of the mise shims. The links allow commands to run outside the workspace without a project configuration and let the restricted exam terminal's `kubectl` and `vim` wrappers invoke their installed executables directly. The Go pin in `mise.toml` matches the `go` directive in `go.mod`, and no Homebrew formula supplies a competing Go. Homebrew bootstraps `mise` and remains available for installing additional CLI tools.

A rebuild after changing a tool pin reuses the cached apt, Homebrew, and `mise` bootstrap layers. Both stages copy `mise.toml`, so any pin change re-runs the Go install step in `dev-base`.

The devcontainer uses docker-in-docker:

- the Docker daemon runs inside the devcontainer
- `kind` creates its cluster within that daemon
- the cluster is isolated from the host
- Docker-in-Docker state persists in a volume across devcontainer rebuilds, so a
  healthy kind cluster survives; `post-create` restarts stopped nodes and waits
  for readiness, recreating the cluster only on failure, node image change, or
  `kindconfig.yaml` change

The Docker feature configuration is intentionally slim: Moby with Buildx and Compose-Switch, no extra Git features or host-bound Docker sockets.

Tools available inside the container:

- Go, `kubectl`, `kind`, `tilt`, `golangci-lint`, `govulncheck`, `act`, `helm`, `vim`, `jq`, `arbitre`, and Renovate (`npm:renovate` with its mise-managed Node runtime) via `mise` (pinned in `mise.toml`)
- Homebrew
- isolated Docker daemon

Homebrew installs `mise` and is available directly for installing additional CLI tools.

After opening in the container, the devcontainer's `post-create` automatically
ensures the kind cluster: it creates it when missing and reuses a surviving
cluster across rebuilds. Check that it is ready:

```bash
kubectl get nodes
```

Then start the app:

```bash
go run ./cmd/ck-train
```

For day-to-day control, prefer Tilt:

```bash
tilt up
```

The `Tiltfile` pre-configures the workflow:

- `cluster-health` runs automatically on startup
- `ck-train-server` starts only after a successful health check
- manual helper resources: `cluster-info`, `kind-create`, `kind-delete`, `kubectl-get-nodes`
- manual `integration-tests` runs `make test-integration` after `cluster-health` succeeds

The `Makefile` is available as an optional CLI fallback:

- `make cluster-info`
- `make kind-create`
- `make kind-delete`
- `make get-nodes`
- `make cluster-health`

The health check provides a quick diagnosis of the context, API reachability, and node-ready status.

Run `make test` anywhere for the cluster-free Go suite. In the running devcontainer,
use `make test-integration` or trigger **integration-tests** in Tilt to verify
`basic-workload` in a temporary namespace on the existing kind cluster.
See [Running tests](docs/development.md#running-tests) for prerequisites and cleanup.

Use **DE** or **EN** on the challenge list or on a challenge page. CK-Train
uses your browser language on the first visit and remembers your choice
in a cookie. Switching languages keeps your progress and cluster resources.
Copy any work you need out of the terminal first. The page reload ends the
session and deletes its temporary files.

The web interface is available at `http://127.0.0.1:8080` by default. `CKTRAIN_ADDR` may be used to change the loopback host or port, but non-loopback bind addresses are rejected intentionally.

Note on isolation:

- The `kind` cluster lives only inside the devcontainer.
- On your macOS host you will not see this cluster as a normal host cluster.
- A healthy kind cluster survives a devcontainer rebuild. If the cluster breaks,
  the next devcontainer start recreates it via the `post-create` fallback, or run
  `make kind-delete` followed by `make kind-create` for a manual clean reset.

## Local Development without Dev Container

If you prefer to work directly on macOS, you need:

- Go (version from `go.mod`)
- `kubectl`
- `kind`
- Docker Desktop

The same workflow applies:

```bash
kind create cluster --name ck-train-kind --config .devcontainer/kindconfig.yaml
go run ./cmd/ck-train
```

## Challenge Format

Each challenge lives in its own directory, for example:

```text
challenges/basic-workload/
	challenge.yaml
	setup/
	solution/
```

`challenge.yaml` describes metadata, setup, reset, hints, the reference solution, and verification rules.

Check types available in the current MVP:

- `resource_exists`
- `field_equals`
- `container_image`
- `deployment_available`
- `pod_ready`
- `service_port`
- `service_selector_matches`
- `configmap_key_exists`
- `secret_key_exists`
- `rbac_can_i`

These cover a wide range of standard CKA and CKAD tasks declaratively. The verifier engine can be extended with additional check types for more complex labs.

See [docs/challenge-format.md](docs/challenge-format.md) for the full schema reference.

## Adding New Challenges

The intended workflow is data-driven:

1. Create a new directory under `challenges/`.
2. Write `challenge.yaml` with metadata and checks.
3. Add setup manifests, hints, and a reference solution.
4. Start the app and verify the new challenge in the UI.
5. Include a [GoDog E2E test](docs/development.md#adding-a-new-challenge) for every new scenario and run `make test-e2e` for CLI and GUI.

Challenges that reuse existing checks and supported fixtures require no Go changes.

## Current State

The current MVP already includes:

- a working web interface
- local progress persistence in `.ck-train-progress.json`
- [`basic-workload`](challenges/basic-workload/challenge.yaml) — create a Deployment and expose it through a Service
- [`broken-deployment`](challenges/broken-deployment/challenge.yaml) — diagnose a missing workload after maintenance and restore availability
- [`rbac-service-account`](challenges/rbac-service-account/challenge.yaml) — grant a ServiceAccount read access to Deployments with a Role and a RoleBinding
- [`broken-service-selector`](challenges/broken-service-selector/challenge.yaml) — repair a Service selector so it routes to the Deployment's Pods
- start, reset, verification, hints, and solution flow

## Planned Next Steps

1. More check types for probes, ConfigMaps, Ingress, and troubleshooting.
2. Multiple challenge sets for CKA and CKAD.
3. An optional cluster adapter so that targets beyond kind can be supported later.
4. Import and export of progress and custom challenge catalogues.

## Documentation

| Document | Description |
|----------|-------------|
| [docs/architecture.md](docs/architecture.md) | System architecture, module overview, data flow |
| [Architecture decisions](docs/adr/README.md) | Reasons and trade-offs behind key design choices |
| [docs/api.md](docs/api.md) | Full HTTP API reference |
| [docs/challenge-format.md](docs/challenge-format.md) | Challenge YAML schema and check type reference |
| [docs/development.md](docs/development.md) | Dev setup, workflow, extending the verifier |