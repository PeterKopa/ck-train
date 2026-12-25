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
| `jq` | Available inside the devcontainer via `mise` |
| `arbitre` | Actions workflow linter; installed in the devcontainer via `mise` from `mise.toml` |
| Renovate | Dependency updates and config validation; installed in the devcontainer via `mise` from `mise.toml` as `npm:renovate` with its mise-managed Node runtime |

Tool versions for the devcontainer (`go`, `kind`, `kubectl`, `tilt`,
`golangci-lint`, `govulncheck`, `act`, `helm`, `vim`, `jq`, `arbitre`, and
Renovate as `npm:renovate` with its mise-managed Node runtime) are pinned in
`mise.toml`.
The base image is digest-pinned; the Homebrew HEAD installer and Debian apt
packages and Homebrew formulas/bottles remain intentional mutable upstream
inputs. See [Devcontainer Notes](#devcontainer-notes).

You do **not** need to install Go, kubectl, kind, or tilt on your host machine —
everything runs inside the devcontainer.

The devcontainer uses Docker-in-Docker with `--privileged` and
`--cgroupns=host`, so use it only for trusted local development, not shared or
untrusted environments.

---

## Getting Started

### 1. Open in Dev Container

1. Install the [Dev Containers](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-containers)
   extension in VS Code.
2. Clone the repository and open it in VS Code.
3. When prompted, click **Reopen in Container** (or run `Dev Containers: Reopen in Container` from the Command Palette).

The devcontainer uses docker-in-docker, so the Docker daemon and kind cluster
state run inside the devcontainer and are separated from the host Docker
socket. The container runs privileged (`--privileged` and `--cgroupns=host`)
to support Docker-in-Docker; treat it as a trusted local development
environment, not a host security boundary. Docker state persists across
container rebuilds, so the cluster survives them.

### 2. Kind Cluster

The devcontainer's `post-create` ensures the kind cluster automatically. It
creates the configured kind cluster (the value of `$CKTRAIN_KIND_CLUSTER`,
defaulting to `<workspace>-kind`) when the cluster is missing and reuses a
cluster that survived a rebuild by starting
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

## Trust Model and Local Security Boundaries

`ck-train` targets local, single-user training. The server binds to a loopback
address, and its browser-origin checks mitigate cross-site requests; they do
not authenticate local processes in the same network namespace. Run the app and
its cluster in a trusted local account or devcontainer, and prefer a
disposable kind cluster and dedicated training kubeconfig over a valuable
kubeconfig.

The in-browser terminal provides learning guardrails, not OS-level isolation:
the restricted shell, tool wrappers, and Vim restricted mode (`-Z`) do not create
a separate UID, filesystem, or namespace boundary. Commands and the editor run
with the server user's UID and can access what OS permissions allow. Each
terminal session receives a server-controlled training kubeconfig without exec
credential plugins, and its `kubectl` wrapper rejects overrides of that
kubeconfig or target (including `--kuberc`, `--proxy-url`, and
`--as-user-extra`, normalized underscore/shorthand variants, and grouped
short-option forms) and fails closed on unrecognized options before the command
and during completion handling. Sanitized kubectl dispatch paths disable kuberc
preferences (`KUBERC=off`, `KUBECTL_KUBERC=false`): runner apply/delete, the
terminal wrapper and completion helper, and the integration health check.
Diagnostic commands such as cluster status and tooling discovery are not
validated challenge dispatches and do not use that sanitized environment.

Challenge packages are trusted operational content. Review imported setup,
reset, and solution manifests before use, and run unfamiliar content only
against a disposable kind cluster.

---

## Tilt Workflow

Tilt is the primary development controller. The `Tiltfile` defines the
following resources:

| Resource | Trigger | Description |
|----------|---------|-------------|
| `cluster-health` | auto on start | Verifies context, API, and node readiness |
| `ck-train-server` | file change | Runs the server; depends on `cluster-health` |
| `cluster-info` | manual | `kubectl cluster-info` |
| `kind-create` | manual | Creates the validated kind cluster (name passed via resource environment) |
| `kind-delete` | manual | Deletes the validated kind cluster (name passed via resource environment) |
| `kubectl-get-nodes` | manual | `kubectl get nodes -o wide` |
| `checks` | manual | Runs linting and tests |
| `integration-tests` | manual | Runs `make test-integration` with the validated cluster name after `cluster-health` succeeds |

The server restarts automatically when Go source files, templates, challenge
files, or `go.mod` change. Tilt validates the effective cluster name before
defining resources and passes it to `make` through the resource environment
rather than interpolating it into a shell command. `make tilt-up` resolves and
validates the same cluster name and exports it as `CKTRAIN_KIND_CLUSTER`
before starting Tilt, so Tilt and the Make targets use one validated target.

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

The cluster name defaults to `<repo-directory>-kind` (falling back to
`ck-train-kind` when the directory-derived name is not valid) and can be
overridden:

```bash
make kind-create CKTRAIN_KIND_CLUSTER=my-cluster
make kind-create KIND_CLUSTER_NAME=my-cluster
CKTRAIN_KIND_CLUSTER=my-cluster make kind-create
```

Precedence is a direct `KIND_CLUSTER_NAME` override (Make command-line or
environment), then `CKTRAIN_KIND_CLUSTER`, then the derived
`<repo-directory>-kind` default. The Makefile and Tiltfile validate the full
name against `[A-Za-z0-9._-]+` before command construction or export; invalid
overrides fail before any kind command runs. Make captures override values as
data, validates them in the recipe shell, and quotes every use (help output,
kind commands using `--name=<value>`, and the `test-integration` and `tilt-up`
exports). Tilt validates the name before defining resources and passes it
through the resource environment. `kind`, Docker, and Kubernetes naming can
impose narrower rules than this ASCII pattern, so prefer lowercase
DNS-label-style names (letters, digits, and hyphens) without leading or trailing
separators.

---

## Running Tests

Run the cluster-free suite with either command.

```bash
make test
go test ./...
```

From the repository root, `go mod tidy -diff` reports whether `go.mod` and
`go.sum` are tidy without rewriting them. `make check` stays unchanged.

The tests in `internal/app/terminal_test.go` and
`internal/app/terminal_security_test.go` cover the WebSocket terminal sandbox
(origin validation, path escaping, and related security invariants) and do not
require a running cluster. The sandbox integration tests skip automatically
when their skip prerequisites (`kubectl`, `tee`, `ls`, and a supported editor)
are missing; when those prerequisites are available they run automatically as
part of `go test ./...`. `whoami` is additionally required for terminal tool
setup, so for `TestTerminalSandbox_RejectsCommonEscapeVectors` a missing
`whoami` makes setup fail rather than the test skipping.

The CI `test` job runs `go mod tidy -diff` after the Go setup and fails on
module-file drift before it runs `go test ./...`; it additionally enforces the
terminal security suite. The job sets up `mise` to install the pinned `kubectl`,
`vim`, and `jq` from `mise.toml`, matching the devcontainer versions and avoiding
CI/devcontainer drift. Its `Verify terminal test prerequisites` step then
verifies that `/bin/bash`, `kubectl`, `tee`, `ls`, `whoami`, `vim`, and `jq` are
available, ensuring the terminal prerequisites and JSON gate tool exist before
the tests run. The dedicated
`Run terminal security suite` step sets `CKTRAIN_REQUIRE_TERMINAL_TOOLS=1` and
runs `go test ./internal/app -run '^TestTerminal(Sandbox|Security)' -count=1 -v -json`,
capturing the JSON event stream. CI fails when no matching test records a pass
or when any matching test is skipped. Because these tests auto-skip locally
when their prerequisites are missing, a plain `go test ./...` could otherwise
pass in CI without exercising the terminal security guards.

The CI `lint` job installs the mise-pinned `golangci-lint` from `mise.toml`
(same version as the devcontainer) and runs `golangci-lint run ./...`. The CI
`govulncheck` job installs both the mise-pinned Go toolchain and the
mise-pinned `govulncheck` from `mise.toml` (same versions as the devcontainer)
and runs `govulncheck ./...`; govulncheck's Go backend requires the
mise-managed Go toolchain instead of a separate setup-go installation.

Validate terminal changes in an environment with the prerequisites present (for
example the devcontainer, which pins the tools in `mise.toml`) using
`go test -v -count=1 ./...` or focused
`go test -v -count=1 -run '^TestTerminal(Sandbox|Security)' ./internal/app`;
verbose output exposes `SKIP` lines and `-count=1` avoids cached results.

### Live challenge test

In the running devcontainer, check `kubectl config current-context` against
`kind-<repo-directory>-kind` (or `kind-$CKTRAIN_KIND_CLUSTER` for a custom cluster).
Run `make test-integration` from the repository root, then manually trigger
`integration-tests` in Tilt to repeat the run. Each invocation runs from scratch.
The live test runs only on request, separately from `make check`.

The live command requires an explicit target: it pins the expected kind context,
verifies the context references the matching kind cluster, writes a temporary
kubeconfig snapshot for the run, checks API and node readiness, and creates a
fresh `ck-train-test-*` namespace. Its kubectl readiness dispatch uses a
sanitized environment with ambient cluster configuration removed and kuberc
preferences disabled (`KUBERC=off`, `KUBECTL_KUBERC=false`). App start, reset,
and verify operations use the same validated target snapshot model and fail
closed on a context mismatch or unreachable API. The command verifies the
unsolved setup, applies the reference solution and waits up to two minutes for
all nine checks to pass.
Failures include the pending check IDs and details. The command deletes its
namespace by UID even on test failure. Confirm each log reports removal and
check `kubectl get namespaces` after both runs. The existing `exam-basic`
exercise and saved progress stay untouched.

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

Renovate grouping is generally configured to open one pull request per topic.
All groups work with the GitHub App token, including GitHub Actions updates that
touch files under `.github/workflows/`:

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
  `golangci-lint`, `tilt`, `helm`, `act`, `vim`, and `jq`, each driven by its
  `mise.toml` pin.
- **Renovate engine** — its own group for the `npm:renovate` pin in
  `mise.toml`.

The Go modules and Kubernetes modules topics set `separateMajorMinor: true`, so
Renovate can open up to two pull requests per topic: one for major updates
(branch `renovate/major-go-modules` or `renovate/major-kubernetes-modules`) and
one combining minor and patch updates (branch `renovate/go-modules` or
`renovate/kubernetes-modules`). A major pull request is titled with ` (major)`
when it holds a single update or updates with different target major numbers;
when several updates share a target major number, the title carries that version
instead, for example `chore(deps): update go-modules to v4`. A major pull request
that only adds an unused module path fails `go mod tidy -diff` and needs a manual
or upstream migration before merge; tidy minor and patch pull requests can
proceed independently.

### Merge Confidence

`config:recommended` includes the `mergeConfidence:age-confidence-badges` preset,
and `renovate.json` also lists it explicitly so the selection remains in place
if the recommended preset changes. It shows the Renovate Merge Confidence
**Age** and **Confidence** columns for eligible patch, minor, and major updates
from supported datasources: `go` (Go modules and the mise-managed
`govulncheck`) and `npm` (`npm:renovate`). Other dependencies such as Docker, GitHub Actions, other mise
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
that the paired Go pins match: `go` in `go.mod` with `go` in `mise.toml`. Other
dev tools are pinned only in `mise.toml`.

Pin new dev tools in `mise.toml` with a matching group in `renovate.json` so
their updates arrive as their own topic pull request.

### Mise npm trust-policy exclusion

`mise.toml` keeps `trust_policy_excludes = ["@yarnpkg/libzip@3.2.2"]` for the
`npm:renovate` tool. This is a reviewed, package-version-scoped exemption for
mise's embedded aube `trustPolicy=no-downgrade` check: the exact
`@yarnpkg/libzip@3.2.2` release has weaker trust evidence than an earlier
release. Review the exemption when Renovate's version or dependency graph
changes, and test with a clean `mise install`; remove it once the resolved graph
no longer triggers the check. Keep any replacement scoped to a reviewed package
version (`<package>@<version>`) rather than a bare package name.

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
   Include the exact schema identity values `apiVersion: cktrain.dev/v1alpha1`,
   `kind: Challenge`, and `spec.cluster: kind`; the loader rejects missing or
   unsupported values with field-specific errors.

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
| `CKTRAIN_KIND_CLUSTER` | `<repo-directory>-kind` | Kind cluster name used by Tilt, Make, and the app; must match `[A-Za-z0-9._-]+` |
| `KIND_CLUSTER_NAME` | unset | Direct Make/Tilt override with higher precedence than `CKTRAIN_KIND_CLUSTER`; must match `[A-Za-z0-9._-]+` |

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
  rebuilds. The Homebrew installer intentionally follows upstream `HEAD` as an
  accepted mutable bootstrap input. Debian apt packages and the Homebrew `mise`
  formula/bottle remain intentional mutable upstream inputs.
- The image uses two stages: `dev-base` installs the apt packages, Homebrew,
  `mise` (bootstrapped through Homebrew), and Go; the final stage starts
  `FROM dev-base` and installs the remaining tools. Changing a tool pin reuses
  the cached apt, Homebrew, and `mise` bootstrap layers. Both stages copy
  `mise.toml`, so any pin change re-runs the Go install step in `dev-base`.
- All dev tools are pinned in `mise.toml` and installed during the image build
  via `mise`: Go, `kubectl`, `kind`, `tilt`, `golangci-lint`, `govulncheck`,
  `act`, `helm`, `vim`, `jq`, `arbitre`, and Renovate (`npm:renovate` with its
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
- The final image stage remains under `USER ${USERNAME}` (`vscode`), so the
  image default runtime user matches `remoteUser: vscode` in `devcontainer.json`.
  Root is used during the earlier apt installation step in `dev-base`; the final
  build stage runs as `${USERNAME}` and uses `sudo ln` to link installed tool
  binaries into `/usr/local/bin`, while the image default runtime user remains
  `vscode`. Because the container also uses `--privileged` and `--cgroupns=host`
  for Docker-in-Docker, treat it as a trusted-local-development environment only,
  not a host security boundary. Changing the runtime user or the image stages
  requires verifying the full container workflow in the devcontainer —
  Docker-in-Docker startup, `post-create`/`post-start` lifecycle scripts, and
  kind operations; that full runtime verification remains pending and a
  successful image build alone does not establish compatibility.
- Vendored frontend assets are documented in
  `internal/app/static/vendor/README.txt`, including xterm.js and
  xterm-addon-fit versions, source URLs, license, transformations, and
  upstream checksums (with local verification notes for the jsDelivr-generated
  CSS). Update that README and verify local checksums with `sha256sum` when
  re-vendoring. Renovate trust-policy rationale and review triggers for the
  `npm:renovate` tool are described under
  [Mise npm trust-policy exclusion](#mise-npm-trust-policy-exclusion).
- The docker-in-docker feature is pinned to a concrete version so updates
  arrive deliberately.
