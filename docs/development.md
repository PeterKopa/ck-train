# Development Guide

This guide covers everything you need to get `ck-train` running locally,
understand the development workflow, and contribute new features or challenges.

---

## Prerequisites

| Tool | Purpose |
|------|---------|
| VS Code | Editor (Dev Containers extension required) |
| Docker Desktop | Provides the container runtime |
| Go | Available inside the devcontainer via `mise`; version follows the `go` directive in `go.mod` |
| `kubectl` | Available inside the devcontainer via `mise` |
| `kind` | Available inside the devcontainer via `mise` |
| `tilt` | Available inside the devcontainer via `mise` |
| `arbitre` | Actions workflow linter; installed in the devcontainer via `mise` from `mise.toml` |
| Renovate | Dependency updates and config validation; installed in the devcontainer via `mise` from `mise.toml` as `npm:renovate` with its mise-managed Node runtime |

Tool versions for the devcontainer (`go`, `kind`, `kubectl`, `tilt`,
`golangci-lint`, `govulncheck`, `act`, `helm`, `vim`, `arbitre`, and Renovate as
`npm:renovate` with its mise-managed Node runtime) are pinned in `mise.toml`.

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
the container and is isolated from the host. Docker state persists across
container rebuilds, so the cluster survives them.

### 2. Kind Cluster

The devcontainer's `post-create` ensures the kind cluster automatically. It
creates `ck-train-kind` (or the value of `$CKTRAIN_KIND_CLUSTER`) when the
cluster is missing and reuses a cluster that survived a rebuild by starting
stopped nodes and waiting for readiness. It recreates the cluster only when
reuse fails, the node image changes, or `.devcontainer/kindconfig.yaml` changes.
On subsequent container starts, `post-start` starts all nodes and checks
readiness, falling back to `post-create` when needed.

`make kind-create` is available for manual use outside the devcontainer or after
`make kind-delete`; it is not required on every open or rebuild.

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

## Dependency Updates (Renovate)

Renovate is pinned in `mise.toml` as `npm:renovate` with a mise-managed Node
runtime. The workflow in `.github/workflows/renovate.yml` executes `renovate`
via `mise` (not `renovatebot/github-action`) and is configured by
`renovate.json`.

### Schedule and manual runs

- Weekly on Friday at 12:00 `Europe/Berlin`.
- On demand from the Actions tab or with:

  ```bash
  gh workflow run renovate.yml --ref main
  ```

Both triggers run the same job and configuration. A manual run outside the
weekly slot can open pull requests for eligible updates that satisfy the
release-age policy without waiting for the weekly run. The workflow is reusable
across repositories and passes the current repository via
`${{ github.repository }}` to Renovate. Scheduled runs execute on the default
branch, and manual runs can target another branch with
`gh workflow run renovate.yml --ref <branch>` once the workflow exists on the
default branch (or from the Actions tab). `--ref` selects the workflow revision
to run, not the base branch Renovate updates; Renovate updates the repository's
default branch. Scheduled runs log at `info`; pass `-f log_level=debug` to enable
debug logging. The workflow creates a short-lived GitHub App installation token
per run with `actions/create-github-app-token` and passes it as `RENOVATE_TOKEN`
only to the Renovate step.

### Topic groups

Renovate grouping is configured to open one pull request per topic. All groups
work with the GitHub App token, including those that update files under
`.github/workflows/` (GitHub Actions and `govulncheck`):

- **Go toolchain** — updates the `go` directive in `go.mod` and the `go` pin in
  `mise.toml` together.
- **Go modules (without Kubernetes)** — non-Kubernetes `require` and `indirect`
  modules.
- **Kubernetes modules** — `k8s.io/**` and `sigs.k8s.io/**` modules.
- **Kubernetes tooling** — `kind`, `kubectl`, and `kindest/node`.
- **GitHub Actions** — all `uses:` references, keeping their SHA pins and
  version comments.
- **Devcontainer/Images** — the docker-in-docker feature and the base image
  digest.
- **Individual tools** — one group each for `govulncheck`, `arbitre`,
  `golangci-lint`, `tilt`, `helm`, `act`, and `vim`. The `govulncheck` update
  moves the pins in `ci.yml` and `mise.toml` together.
- **Renovate engine** — its own group for the `npm:renovate` pin in
  `mise.toml`.

### Merge Confidence

`config:recommended` includes the `mergeConfidence:age-confidence-badges` preset,
and `renovate.json` also lists it explicitly so the selection remains in place
if the recommended preset changes. It shows the Renovate Merge Confidence
**Age** and **Confidence** columns for eligible patch, minor, and major updates
from supported datasources: `go` (Go modules and `govulncheck`) and `npm`
(`npm:renovate`). Other dependencies such as Docker, GitHub Actions, other mise
tool lookups, and conda do not receive these columns. The columns are
informational and do not affect grouping, release-age requirements, or merging.

### Release-age policy and merging

`minimumReleaseAge: "7 days"` applies to regular updates. Vulnerability alerts
explicitly set `vulnerabilityAlerts.minimumReleaseAge: null`, so security fixes
are proposed immediately instead of waiting 7 days; they remain separate pull
requests outside the topic groups (not grouped, no automerge). Only two
configured lookups use `minimumReleaseAgeBehaviour: "timestamp-optional"`:
Dockerfile digest updates and the docker-in-docker feature may be proposed with
a warning when no release timestamp is available; all other updates require a
release timestamp.

Updates inside the release-age window appear as pending in the Dependency
Dashboard issue. To request a pending update, select it in the Dependency
Dashboard and start a run manually with `gh workflow run renovate.yml --ref main`
(or from the Actions tab). Renovate has no automerge and no approval workflow;
merging stays manual.

### Credentials

Renovate authenticates with a dedicated GitHub App. Store the App Client ID as
the repository variable or secret `RENOVATE_ID`, and store the App private key
(`.pem`, from the App settings Credentials → Key pairs → New key) as the
repository secret `RENOVATE_PRIVATE_KEY`. The secret holds the App private key
content, not a client secret or PAT.

Create a GitHub App with its webhook inactive and install it on the repositories
where the workflow runs (for this repository, `PeterKopa/ck-train`). Grant these
repository permissions for this setup (Renovate's GitHub App docs also list
Administration and Checks, which this workflow does not request):

- Commit statuses: read/write
- Contents: read/write
- Dependabot alerts: read
- Issues: read/write
- Metadata: read (mandatory)
- Pull requests: read/write
- Workflows: read/write

Merge queues and organization Members are not required for this setup.

The workflow requests only the needed permissions via `permission-*` inputs:
Contents read/write, Issues read/write, Pull requests read/write, Workflows
read/write, Commit statuses read/write, and Dependabot alerts read.

The workflow mints a short-lived installation token per run with
`actions/create-github-app-token`, scoping it to the current repository with the
dynamic owner and repository inputs; the token expires after one hour or is
revoked after the job and is passed as the `RENOVATE_TOKEN` environment variable
only to the Renovate step. No PAT or manual installation-token rotation is
needed. Protect the App private key and rotate or revoke it if compromised.
Workflow-file updates are supported.

Vulnerability-alert pull requests additionally require GitHub's dependency graph
and Dependabot alerts to be enabled on the repository; token permissions alone
are not sufficient.

### Configuration changes and new tools

The `renovate-config` job in `.github/workflows/ci.yml` installs the pinned
Renovate tool via mise and runs
`renovate-config-validator --strict --no-global renovate.json`. It also checks
that the paired pins match: `go` in `go.mod` with `go` in `mise.toml`, and
govulncheck in `ci.yml` with `mise.toml`.

Pin new dev tools in `mise.toml` with a matching group in `renovate.json` so
their updates arrive as their own topic pull request.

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
├── mise.toml             # Pinned devcontainer tools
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
- The docker-in-docker feature persists `/var/lib/docker` in a Docker volume
  across container rebuilds, so the kind cluster and its node containers
  survive. `post-create` restarts stopped nodes and verifies readiness,
  recreating the cluster only when reuse fails, the node image changes, or
  `.devcontainer/kindconfig.yaml` changes. Use `make kind-delete` followed by
  `make kind-create` for a manual clean reset.
- The base image `mcr.microsoft.com/devcontainers/base:bookworm` is pinned by
  digest in `.devcontainer/Dockerfile` to keep the base image consistent across
  rebuilds. Apt packages, the Homebrew installer, and the `mise` formula remain
  mutable upstream inputs.
- The image uses two stages: `dev-base` installs the apt packages, Homebrew,
  `mise` (bootstrapped through Homebrew), and Go; the final stage starts
  `FROM dev-base` and installs the remaining tools. Changing a tool pin reuses
  the cached apt, Homebrew, and `mise` bootstrap layers. Both stages copy
  `mise.toml`, so any pin change re-runs the Go install step in `dev-base`.
- All dev tools are pinned in `mise.toml` and installed during the image build
  via `mise`: Go, `kubectl`, `kind`, `tilt`, `golangci-lint`, `govulncheck`,
  `act`, `helm`, `vim`, `arbitre`, and Renovate (`npm:renovate` with its
  mise-managed Node runtime). The final stage links installed commands into
  `/usr/local/bin`, ahead of the mise shims on the image's default `PATH`.
  Interactive shells also initialize Homebrew, which prepends Homebrew's
  directories, while `/usr/local/bin` stays ahead of the mise shims. The links
  allow commands to run outside the workspace without a project configuration
  and let the restricted exam terminal's `kubectl` and `vim` wrappers invoke
  their installed executables directly. The Go version in `mise.toml` matches
  the `go` directive in `go.mod`, and Go is installed in the user's `mise`
  data directory rather than through Homebrew.
- Homebrew bootstraps `mise` and remains available for installing additional
  CLI tools.
- The installed commands are available without downloading on first use in
  non-interactive lifecycle scripts and interactive shells; the mise shims
  directory remains on `PATH` for workspace use.
- The docker-in-docker feature is pinned to a concrete version so updates
  arrive deliberately.
