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
| `trivy` | Vulnerability scanner for the opt-in E2E container browser image; installed in the devcontainer via `mise` from `mise.toml` as `aqua:aquasecurity/trivy` |
| `tilt` | Available inside the devcontainer via `mise` |
| `jq` | Available inside the devcontainer via `mise` |
| `arbitre` | Actions workflow linter; installed in the devcontainer via `mise` from `mise.toml` |
| Renovate | Dependency updates and config validation; installed in the devcontainer via `mise` from `mise.toml` as `npm:renovate` with its mise-managed Node runtime |

Tool versions for the devcontainer (`go`, `kind`, `kubectl`, `tilt`,
`golangci-lint`, `govulncheck`, `act`, `helm`, `vim`, `jq`, `arbitre`,
`aqua:aquasecurity/trivy`, and Renovate as `npm:renovate` with its
mise-managed Node runtime) are pinned in `mise.toml`. The base image is
digest-pinned; the Homebrew HEAD installer and Debian apt packages and Homebrew
formulas/bottles remain intentional mutable upstream inputs. See
[Devcontainer Notes](#devcontainer-notes).

You do **not** need to install Go, kubectl, kind, a host browser, or tilt on
your host machine — everything runs inside the devcontainer. The E2E browser is
not installed on the host or in the devcontainer image; it runs in a derived,
commit-pinned Linux container image built and scanned by the E2E browser gate.

### Container browser architecture and prerequisites

The opt-in E2E playability suite runs headless Chromium in a derived Docker
image defined by `internal/e2e/browser.Dockerfile`. The Dockerfile starts from
`chromedp/headless-shell:<pinned four-part base version>@sha256:<pinned base
digest>`; Renovate updates that `FROM` tag and digest, while the repository
checks the pin directly from the Dockerfile. OS packages are refreshed with
`apt-get upgrade`. The image owns its entrypoint instead of patching upstream
`/headless-shell/run.sh`: `internal/e2e/browser-entrypoint.sh` is copied to
`/usr/local/bin/ck-train-e2e-browser-entrypoint` with mode `0755`, and that path
is the Dockerfile `ENTRYPOINT`. The script starts
`socat TCP4-LISTEN:9222,fork,bind=127.0.0.1 TCP4:127.0.0.1:9223 &` so port
`9222` binds IPv4 loopback only and forwards to loopback `9223`, then execs
`/headless-shell/headless-shell --no-sandbox --use-gl=angle
--use-angle=swiftshader --remote-debugging-port=9223 "$@"`. Chromium is not
launched during the image build. Derived marker and source labels identify the
image as repository-built.

`make test-e2e`, the compiled `internal/e2e` binary, `make e2e-browser-build`,
`make e2e-browser-scan`, and the live Go test all use the same Go browser gate
whenever a default-channel GUI feature or standalone browser mode needs it.
Before any browser build or Trivy scan, every entry path parses and validates
environment options (capture modes, reuse-only, concurrency cap, artifact
destination with an effective write/traversal probe) and checks `kind`,
`kubectl`, the terminal prerequisites, and supported editor. Suite-mode entry
paths (`make test-e2e`, the suite-mode binary, and the live playability harness)
also discover and validate the suite features and fixtures (paired-channel
recipes, command tables, and fixture manifests) before any browser provisioning
or Kubernetes target acquisition. Standalone `--browser-build` and
`--browser-scan` modes (and `make e2e-browser-build` / `make e2e-browser-scan`)
perform the shared environment and prerequisite validation plus the browser
prerequisites, but do not discover or validate the suite feature tree or
fixtures. Malformed suite feature trees fail before any browser provisioning.
Suites that use the default channels but contain only CLI examples skip browser
prerequisites, build, and scan; browser-needing paths additionally validate the
Docker daemon, Docker buildx plugin, and `trivy` (including bounded mise shim
resolution when applicable). Invalid setup exits before browser build or Trivy
database download. The gate then:

1. Build the derived image from the embedded repository Dockerfile and staged
   entrypoint script with `docker build --pull=false --no-cache -q` into the
   local destination tag. `CKTRAIN_E2E_BROWSER_IMAGE` configures only that
   destination tag and must be a local `<repository>:<tag>` reference without
   a digest or registry; the default is `ck-train-e2e-browser:local`. Arbitrary
   prebuilt image references are not accepted as a skip-build override. The
   bounded `docker buildx version` prerequisite failure uses exit code `2` and
   an actionable message: install the Docker buildx plugin (for example the
   `docker-buildx-plugin` package or `~/.docker/cli-plugins/docker-buildx`) or
   run in the devcontainer/CI where buildx is included.
2. Capture the immutable image ID produced by the build, resolve the destination
   tag once, and require exact equality before continuing. The build stage
   prints `E2E browser image ID: <sha256:...>`.
3. Inspect that exact image ID before scanning: derived marker/source labels,
   entrypoint `/usr/local/bin/ck-train-e2e-browser-entrypoint`, image runtime
   configuration, CDP ports `9222/tcp` and `9223/tcp`, and the expected base
   version parsed from the Dockerfile `FROM` line.
4. Scan that same immutable image ID with Trivy and launch only that ID with
   `docker run --pull=never`. A build, identity, validation, or scan failure
   blocks container launch and every Kubernetes mutation.

`make test-e2e` invokes one Go entry path: `go mod download`, then
`GOPROXY=off GOTOOLCHAIN=local go run ./internal/e2e`. Inside Go, default-
channel GUI suites log and run the ordered stages visibly (the standalone
`make e2e-browser-build` and `make e2e-browser-scan` modes remain separate
manual steps):

1. `[e2e] stage 1/3: browser image build` builds and validates the derived
   image and prints `E2E browser image ID: <sha256:...>`.
2. `[e2e] stage 2/3: browser image scan` receives the built immutable ID from
   stage 1, resolves the destination tag once, requires exact equality,
   validates and scans that same immutable ID exactly once, and prints
   `E2E browser scanned image ID: <sha256:...>`.
3. `[e2e] stage 3/3: e2e suite` launches only the scanned immutable ID with
   `docker run --pull=never` before touching Kubernetes targets. A default-
   channel CLI-only suite logs that the browser gate is skipped and proceeds
   directly to the suite stage without browser build or scan.

`CKTRAIN_E2E_BROWSER_IMAGE_ID`, when set, is only an additional equality
constraint in the gate: the build and mandatory scan still always run, and a
caller-supplied matching ID cannot skip a failed build or scan. A mismatch
stops before scanning or before the suite. `make e2e-browser-build` and
`make e2e-browser-scan` remain standalone manual targets that run the same
setup validation and then only the build/validation or resolve/validate/scan
step. `--browser-build` builds and validates the derived image; standalone
`--browser-scan` resolves the existing local destination tag once, checks any
optional expected ID equality, inspects that immutable image, and scans it.

The scan policy is fixed in Go: a fresh private temporary working directory is
created and removed after each scan, while the Trivy database uses a controlled
persistent private cache under the user cache directory
(`<user-cache>/ck-train/e2e-trivy-cache`, mode `0700`, symlinks rejected).
Ambient `TRIVY_*` variables are stripped; `TRIVY_CACHE_DIR` and `TRIVY_TEMP_DIR`
are set explicitly, along with `-c "" --ignorefile ""` and
`trivy image --cache-dir <private> --image-src docker --scanners vuln
--ignore-unfixed --severity HIGH,CRITICAL --exit-code 1 --no-progress`.
Database downloads are allowed into the persistent cache so repeated local
scans reuse the database instead of downloading it again; resolution and the
scan are bounded by the scan timeout. `--ignore-unfixed` reports only fixable
HIGH/CRITICAL findings; this intentionally scans OS packages in the derived
image and does not claim coverage of Go-module or Chromium binary
vulnerabilities not represented as OS packages. The image contains only the
pinned base, OS package upgrades, and the owned entrypoint script. Update the
base pin through Renovate; because the loopback bind and Chromium flags live in
our entrypoint script instead of an upstream script checksum patch, a base
tag/digest update does not require updating a script checksum. Review the base
release and run `make e2e-browser-build` and `make e2e-browser-scan` after
review.

The launched browser container uses a unique run-owned name and hardened flags:
`--pull=never`, `--network host`, `--user nobody`, `--shm-size=2G`, `--init`,
`--cap-drop=ALL`, `--security-opt no-new-privileges`, `--read-only`,
`--tmpfs /tmp:rw,nosuid,size=128m`, and `-e HOME=/tmp`, with no host mounts,
Docker socket, or credentials. Explicit empty proxy environment variables are
passed to neutralize Docker CLI automatic proxy injection from
`~/.docker/config.json`. The owned entrypoint keeps the `--no-sandbox` Chromium
flag; containment therefore relies on the container boundary, dropped
capabilities, non-root user, read-only root, no-new-privileges, and
loopback-only CDP proxy bind. `--network host` is a deliberate trust boundary so
Chromium can reach the fixture server on `127.0.0.1`; treat the browser
container as trusted local test infrastructure and keep non-loopback access to
`9222`/`9223` blocked by the loopback-only entrypoint bind.

The gate serializes ownership across processes sharing the fixed ports with a
bounded file lock, checks contention on both `127.0.0.1:9222` and
`127.0.0.1:9223` before launch, and fails without attaching to or removing a
competing service. Startup validates the owned container's running state and
scanned image ID, reads bounded sanitized logs to extract the exact
`DevTools listening on ws://127.0.0.1:9223/devtools/browser/<UUID>` line, and
polls `http://127.0.0.1:9222/json/version` through a fixed loopback HTTP client
with proxies disabled (`Proxy: nil`) and redirects rejected. The CDP version
must exactly match the pinned four-part base version, the advertised WebSocket
URL must use the approved loopback authority with no userinfo, query, or
fragment, and its UUID must match the owned startup logs. Each GUI Example gets
its own remote CDP allocator connection and `WithNewBrowserContext` target
inside the same owned browser container, so disposing one Example's context
closes only its own target/browser context and connection while peer Examples
keep running. Cleanup removes only the owned container with a fresh bounded
context on success, failure, timeout, cancellation, or partial create, verifies
absence, and reports any unconfirmed cleanup with the owned container name
without masking the original error. Raw browser logs and CDP URLs are kept out
of uploads and reports.

Outside the devcontainer and hosted CI, provision these live E2E prerequisites
yourself: a reachable Docker daemon, a local `docker` CLI with the Docker
buildx plugin (`docker buildx version` must succeed; install the
`docker-buildx-plugin` package or `~/.docker/cli-plugins/docker-buildx` on
native/host Docker Desktop or Colima, while the devcontainer and CI images
include buildx), Go dependencies resolved before execution (`make test-e2e`
runs `go mod download` before launching with `GOPROXY=off GOTOOLCHAIN=local`),
`kind`, `kubectl`, `trivy` 0.77.0 (mise-managed in the devcontainer),
`/bin/bash`, `tee`, `ls`, `whoami`, and a supported editor (`vim`, or
`vi --help` reporting `-Z`/restricted mode). The gate requires network access
during provisioning for the pinned base image pull (first build), apt package
refresh/upgrade in the derived build, and public Trivy database downloads;
normal Go dependencies are resolved during the provisioning `go mod download`
step, and repeated Trivy scans reuse the private persistent cache. Permitted
runtime image pulls are `kindest/node:v1.37.0` (from
`.devcontainer/post-create.sh`) and the `nginx:1.27` workload image used by the
shipped recipe. To reduce live latency, prefetch images with
`docker pull kindest/node:v1.37.0`, `docker pull nginx:1.27`, and
`kind load docker-image nginx:1.27 --name <cluster>` before running the live
suite. No `ffmpeg` installation is required.

The container browser path is configured for Linux containers. Verification
status is separated by platform: the live playability suite is exercised in the
local Linux devcontainer provided by this repository, while the hosted
`ubuntu-latest` amd64 E2E job is configured but is not claimed as verified
until a successful run is recorded in its workflow evidence. Native macOS
remains unverified: it requires Docker Desktop or Colima with the Docker buildx
plugin (`docker buildx version` must succeed, for example via
`docker-buildx-plugin` or `~/.docker/cli-plugins/docker-buildx`) plus the same
`vim -Z`/terminal prerequisites, and needs proof of both macOS-to-CDP loopback
and container-to-host fixture loopback reachability, platform-matching image
architecture, and preserved loopback `Host`/`Origin` headers before it can be
documented as supported. Claim other platforms or architectures, including
hosted amd64 and arm64, only after a live playability pass is recorded in the
corresponding environment's evidence.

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

The app is available at [http://localhost:8080](http://localhost:8080). The devcontainer forwards port 8080 explicitly via `forwardPorts`, so the app is reachable in the browser right after the server starts, independent of VS Code's automatic port detection.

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
make e2e-browser-build # Validate setup, build and validate the derived E2E browser image
make e2e-browser-scan # Validate setup and scan the built E2E browser image with Trivy
make test-e2e       # Validate setup, visibly build and scan, then run the opt-in GoDog suite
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
kind commands using `--name=<value>`, and the `test-integration`, `test-e2e`,
and `tilt-up` exports). Tilt validates the name before defining resources and
passes it through the resource environment. `kind`, Docker, and Kubernetes
naming can impose narrower rules than this ASCII pattern, so prefer lowercase
DNS-label-style names (letters, digits, and hyphens) without leading or trailing
separators.

`make test-e2e` resolves and validates the same cluster name and exports it as
`CKTRAIN_KIND_CLUSTER`, downloads Go modules with `go mod download`, and then
invokes one Go entry path with `GOPROXY=off GOTOOLCHAIN=local go run
./internal/e2e`. Inside Go, full setup validation runs before browser build or
Trivy scan: environment options including capture modes, reuse-only,
concurrency and browser concurrency values up to the supported cap, and
artifact destination; the `kind`, `kubectl`, terminal, and editor
prerequisites; Docker daemon and buildx plugin; and `trivy` resolution.
Invalid setup exits before building the image or downloading the Trivy database.
The Go entry then logs and runs the ordered stages visibly:

1. `[e2e] stage 1/3: browser image build` builds and validates the derived
   image and prints `E2E browser image ID: <sha256:...>`.
2. `[e2e] stage 2/3: browser image scan` receives the built immutable ID,
   verifies the destination tag still resolves to it, validates and scans only
   that immutable ID exactly once, and prints
   `E2E browser scanned image ID: <sha256:...>`.
3. `[e2e] stage 3/3: e2e suite` launches only that scanned immutable ID with
   `docker run --pull=never` before touching Kubernetes targets.

`make test-e2e` does not split the gate across separate subcommand invocations
and does not use an environment image ID to skip build or scan.
`CKTRAIN_E2E_BROWSER_IMAGE_ID`, when set, is an optional equality constraint:
the gate still always builds and scans, and a matching caller-supplied ID
cannot bypass a failed build, validation, or scan. `make e2e-browser-build` and
`make e2e-browser-scan` remain standalone manual targets; each runs the shared
environment and prerequisite validation (without suite feature/fixture
preflight) and then only runs the Go build (`--browser-build`) or
resolve/validate/scan (`--browser-scan`) step. Standalone scan requires the
local destination tag to exist and does not build it. Running the direct CLI
in suite mode (`go run ./internal/e2e` or the compiled binary without a
standalone browser flag) preserves the same full in-process gate: validated
setup, suite feature/fixture preflight, derived image build (including the
bounded buildx prerequisite check), identity validation, mandatory Trivy scan,
and suite launch before any Kubernetes target mutation. Run the suite with
explicit concurrency in CI-style reuse-only mode, for example:

```bash
E2E_CONCURRENCY=1 E2E_BROWSER_CONCURRENCY=1 CKTRAIN_E2E_REUSE_ONLY=1 make test-e2e
```

The suite discovers and validates its features and fixtures, then preflights
the cluster name, artifact destination (with an effective write and traversal
probe in the destination or nearest usable ancestor), tool, scanner, and editor
prerequisites before running the container browser build/validate/scan gate and
before starting the owned container or acquiring a Kubernetes target. The compiled Go entry point (`go build ./internal/e2e`, then
run the built binary directly; it also accepts `--browser-build` and
`--browser-scan` for the standalone browser steps) uses exit code `0` only when
the operation returns no error and the report passed, exit code `1` for suite,
target, or cleanup failures, and exit code `2` for invalid setup or missing
prerequisites, including a blocked browser build/validation/scan, without
touching a cluster or launching Examples. `make test-e2e` invokes the entry
point through `go run`, so `go run` and Make report pass/fail and do not
preserve the exact `0`/`1`/`2` distinction; build and run the binary directly
when you need those exit codes.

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

The dedicated `e2e` job in `.github/workflows/e2e.yml` runs the live
playability suite on `ubuntu-latest`. It installs the mise-pinned `kubectl`,
`kind`, `vim`, and `aqua:aquasecurity/trivy` (0.77.0) via `mise-action`,
verifies the prerequisites, creates one job-owned cluster, and runs
`make test-e2e` in reuse-only mode with explicit concurrency `1`/`1`. The job's
`make test-e2e` invocation builds, validates, and scans the derived container
browser image before launching a browser or Example; a blocked scan leaves the
job red without launching the browser or Examples. The job keeps its 30-minute
`timeout-minutes` budget; the `Create job-owned kind cluster` step has a
6-minute `timeout-minutes` bound and the `Run E2E suite` step has a 20-minute
`timeout-minutes` bound, while the remaining fast steps rely on the job
timeout. Runner overhead and cancellation handling mean the reserved budget is
not an absolute guarantee. The staging step writes the NUL-delimited artifact
path list to a temporary file under `RUNNER_TEMP` outside the upload tree
(removed on exit), fails the step when `find` fails, and copies only regular
allowlisted files while rejecting symlinks. The job stages and uploads
allowlisted artifacts when present before deleting only its job-owned cluster in
a final `if: always()` step; teardown is attempted even after failures. The
`arbitre`, `lint`, `test`, `govulncheck`, and `renovate-config` jobs remain
cluster- and browser-independent.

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

### Language tests

Run `go test ./internal/app -run 'Test(RequestLocale|LanguageSwitch|LocalizedChallengeAPI|PreferenceCookieTransport)'`
to check language precedence, both translations and persistence. The GoDog
scenario in `internal/app/testdata/language.feature` uses the real HTTP
handlers with a temporary progress file and requires no cluster.
The live GUI playability suite pins German, builds its expectations from the
German map entries, and requests German explicitly so its terminal and status
assertions stay stable across browser environments.

### E2E playability suite

The opt-in E2E suite lives in `internal/e2e` and drives each challenge
through the same ordered commands on the CLI and browser channels.
For example, see
`internal/e2e/features/playability/basic-workload.feature`: one
`@paired-playability` outline has one `CLI` row and one `GUI` row with the same
command table. Feature discovery walks `internal/e2e/features/` recursively;
outlines are identified by feature URI and source location, so expanded titles
do not determine namespace identity. Mark paired recipes with
`@paired-playability`; each tagged outline requires exactly one CLI and one GUI
row before any Kubernetes mutation.

Shared steps cover starting a challenge by registry ID through a selected
channel, an optional baseline check-ID table after Start, a validated
`kubectl` command table, and eventual verification of all challenge checks.
Each row carries exactly one `{{namespace}}` placeholder as the namespace flag
value; the single exception is a `create rolebinding` row, which carries it a
second time as the namespace part of `--serviceaccount={{namespace}}:<name>`.
Supported `kubectl` command families are `create deployment`, `patch
deployment`, `patch service`, `expose deployment`, `get deployment`, `create
role`, and `create rolebinding`. `patch service` accepts one DNS-1035 Service
name with `-n {{namespace}}`, `--type=json`, and one inline `-p`/`--patch`
JSON Patch payload; each operation must be `replace` on a single selector
entry at `/spec/selector/<label-key>` with a validated label key and value.
`get deployment` accepts one deployment name plus
`--output='custom-columns=IMAGE:.spec.template.spec.containers[0].image'` as a
diagnostic command; its media-guard allowlist admits only the `IMAGE` header
while that command is configured. Image-reference output lines require a
separate exact allowance from fixture checks or validated image flags.
The fixture supports `v1` Namespace and ServiceAccount, `apps/v1` Deployment,
`v1` Service, and `rbac.authorization.k8s.io/v1` Role and RoleBinding, with
exactly one suite-owned Namespace per fixture. It remaps namespace references
into a fresh per-Example namespace in the Namespace manifest's
`metadata.name`, manifest `metadata.namespace`, RoleBinding
`subjects[].namespace`, a Namespace check's `resource.name`, check
`resource.namespace`, and `rbac_can_i` `subject.namespace`, rewrites namespace
references in translations and hint text, and skips hints without a `file`
when copying hint files. Preflight rejects unsupported manifests and unhandled
source-namespace references in manifest and check scalars, except check `id`
and `type` fields.

On the `GUI` channel, the `broken-image` example
(`internal/e2e/features/playability/broken-image.feature`, run through
`make test-e2e`) also exercises the first hint flow after Start: it clicks the
first hint button, observes the browser issuing
`GET /api/challenges/broken-image/hints/1`, validates the localized response
against the materialized fixture expectation, and asserts that the visible
`#content-box` renders the localized `Hinweis 1: <title>` heading and fixture
body. The hint step uses a bounded operation context for the click, request,
response, and rendering assertions, and fails closed with explicit errors when
the request, payload, or rendered DOM differs from the fixture.

Cluster-free tests run with `go test ./...` and `make test` (including the E2E
unit tests, which use fakes and a minimal fake CDP endpoint and do not need a
cluster, Docker, Trivy, or a browser). The live opt-in Go test
`CKTRAIN_E2E_LIVE=1 go test ./internal/e2e -run TestLivePlayability -count=1`
is a separate evidence harness: it shares the validated environment/options
parsing, prerequisite preflight, and suite feature/fixture preflight with the
CLI entry path before browser provisioning or initial target acquisition, honors the
validated reuse-only option and expected-ID equality constraint, and prepares
the same gated derived image once,
runs two complete suite invocations (capture-enabled first, then
capture-disabled), and performs additional non-zero/disconnect and parallel
capture probes using that same gated browser manager and image. The parallel
probe exercises two concurrent GUI contexts in one owned browser container
(`maxActive=2`) and verifies while both are active that they have distinct
browser context and target identities plus unique per-context terminal markers,
with positive own-marker and negative peer-marker assertions and isolated
per-context storage markers. It verifies peer survival after the first context
closes and seals bounded artifacts per namespace, recording video frame counts
and archive limits from the generated `video-frames.zip` manifest. The live
harness is not equivalent to a single `make test-e2e` invocation. Both paths
need a healthy kind cluster, a reachable Docker daemon, and a passing browser
build/scan gate; when `CKTRAIN_E2E_REUSE_ONLY` is not `1`, either path can
create an absent named cluster after confirmed absence, and neither deletes the
cluster locally. `make test` and `make check` remain cluster-, Docker-, and
browser-independent. The contributor checklist for adding an E2E case is:

1. Add a feature or outline under `internal/e2e/features/` (for example under
   `playability/`) and select the challenge by registry ID and the channel
   through the Examples `channel` column.
2. Reuse the baseline, command-table, and verification steps; supply a
   compatible challenge fixture under `challenges/` when adding a supported
   recipe, and add an explicit tested rule only when introducing a new
   supported manifest shape or behavior.
3. Run the cluster-free checks (`go test ./...`, `make test`, and `make check`)
   and then the opt-in live recipe in the devcontainer or a verified hosted E2E
   run. Use the shared browser lifecycle for GUI cases: one suite-owned browser
   container, one independent remote CDP allocator connection and isolated
   `WithNewBrowserContext` context per GUI Example, observers registered before
   navigation, distinct context/target identities and per-context markers in
   parallel runs, and per-Example cleanup before terminal drain.

#### Local cluster lifecycle and hosted CI ownership

Locally, the suite resolves the cluster name with the same precedence and
validation as Make, discovers the exact named kind cluster, and obtains a
fresh named kubeconfig into a private suite-owned file (mode `0600` in a
`0700` directory) that it passes explicitly as `--kubeconfig` without changing
your active context. A healthy existing cluster is reused unchanged. When the
named cluster is confirmed absent and reuse-only mode is off, the suite creates
the `CKTRAIN_KIND_CLUSTER` cluster with `.devcontainer/kindconfig.yaml` and the
single validated `KIND_NODE_IMAGE` pin parsed from `.devcontainer/post-create.sh`,
using a private kubeconfig and bounded readiness checks. The local suite never
deletes the cluster, including after a failed creation; it prints cluster
ownership and the manual cleanup hint `kind delete cluster --name <name>`.

The CLI entry point prints per-example outcomes, published artifact paths, the
cluster ownership and manual delete hint, and `RenderRecoveryReport` for
acquired or attempted targets. Recovery guidance explains how to create a
fresh private kubeconfig (`umask 077`, `mktemp` directory,
`kind get kubeconfig --name <name>`, `chmod 600`) and pass `--kubeconfig`
explicitly to every `kubectl` command, inspect retained namespaces, verify the
recorded namespace UID, and use `CleanupRecoveryNamespace` with its UID
precondition, NotFound already-absent barrier, and replacement-UID conflict
check. Successful namespaces with `already-absent` deletion are excluded from
per-namespace recovery guidance even when a UID was recorded; retained
namespaces keep their UID-safe inspection and cleanup guidance.

The hosted `e2e` job in `.github/workflows/e2e.yml` is configured for
`ubuntu-latest` and owns one cluster named
`ck-train-e2e-<run_id>-<run_attempt>` for its create, run, and delete steps,
with a job-private `KUBECONFIG` and job-scoped `E2E_ARTIFACT_DIR`. This
workflow configuration is not presented as a verified amd64 run until a
successful workflow run is recorded. It parses the validated `KIND_NODE_IMAGE`
declaration from `.devcontainer/post-create.sh` as data, creates the cluster
with an explicit `--kubeconfig`, waits for nodes to be Ready, and runs
`make test-e2e` with
`CKTRAIN_E2E_REUSE_ONLY=1`, `E2E_CONCURRENCY=1`,
`E2E_BROWSER_CONCURRENCY=1`, `E2E_VIDEO=off`, and screenshots set to
`always` when the optional `workflow_dispatch` `e2e_capture` input is true or
`on-failure` otherwise. Reuse-only mode never creates another cluster when
discovery is missing or fails. Inside `make test-e2e`, suites whose features
include default-channel GUI cases run the visible ordered stages to build,
validate, and scan the immutable derived image before the suite stage binds
that scanned image ID and launches a browser or Example or mutates the
Kubernetes target; the shipped paired features exercise this path and a blocked
scan exits before browser launch and Example execution while teardown still
attempts to remove the job-owned cluster. Default-channel CLI-only suites skip
browser prerequisites and provisioning after feature discovery/validation. The
job stages and uploads allowlisted artifacts before a final `if: always()`
delete step. The job keeps its 30-minute timeout; `Create job-owned kind
cluster` has a 6-minute step timeout and `Run E2E suite` has a 20-minute step
timeout, while the remaining fast steps rely on the job timeout. Runner
overhead and cancellation handling mean this is a reserved budget rather than
an absolute guarantee. The staging step writes the
`find -P` NUL-delimited path list to a temporary file under `RUNNER_TEMP`
outside the upload tree (removed on exit) so a `find` failure fails the step
under `set -e`, then copies only regular allowlisted files into the private
staging directory while rejecting symlinks; the upload step uses
`if-no-files-found: ignore` and cannot skip teardown. The delete step logs its
attempt, validates the exact job-owned cluster name, attempts
`kind delete cluster --name "${CKTRAIN_KIND_CLUSTER}"` directly, and then
verifies absence with `kind get clusters`. It exits nonzero when `kind get
clusters` fails or the cluster is still listed; if deletion reports an error
but absence is confirmed, it logs that cleanup is resolved. Teardown remains
best-effort if the runner is lost. Other CI jobs remain cluster- and
browser-independent.

#### Artifact and capture troubleshooting

Capture is diagnostic only and never changes the Example outcome.
`E2E_SCREENSHOTS` accepts `on-failure` (default), `always`, and `off`;
`always` captures named `ready`/`verified` checkpoints plus failure
screenshots, while `on-failure` retains failure screenshots only. Screenshots
target `#terminal`, `#status-box`, and `#results-list`, with a bounded viewport
fallback. `E2E_VIDEO` accepts `off` (default), `on-failure`, and `always`; it
records bounded CDP `Page.startScreencast` JPEG frames into `video-frames.zip`
with a `manifest.json` (no `ffmpeg` required). Default caps are 640x480, 10
fps, 60 seconds, 300 frames / 20 MiB per Example, queue depth 64, and a 200 MiB
suite media budget; excess frames are dropped without blocking automation.
Capture errors are reported in `CaptureErrors` and remain informational.

Captures stay private until media eligibility and publication checks pass.
Published artifacts are limited to generated allowlisted names:
`transcript.txt`, `verification.json`, named eligible PNG screenshots, and
`video-frames.zip`. Kubeconfigs, browser profiles, auth headers, raw environment
dumps, and unrestricted traces are excluded; failed Examples keep sanitized
diagnostics and retain their Kubernetes namespaces for inspection, and
capture-with-sentinel tests verify rejection of sensitive content. The hosted
CI staging step writes the NUL-delimited artifact path list to a temporary file
under `RUNNER_TEMP` outside the upload tree (removed on exit), fails the step if
`find` traversal fails, and copies only regular allowlisted files into a clean
upload directory while rejecting symlinks before uploading the artifact for 7
days.
Useful debugging settings are `E2E_SCREENSHOTS=always E2E_VIDEO=always`, an
explicit writable `E2E_ARTIFACT_DIR`, and `CKTRAIN_E2E_BROWSER_IMAGE` set to a
validated local destination tag when a non-default local build tag is needed.
When browser setup fails, resolve the reported prerequisite first: a missing
`docker`/`trivy`, a missing or broken Docker buildx plugin (`docker buildx
version` fails; install the `docker-buildx-plugin` package or
`~/.docker/cli-plugins/docker-buildx`, or run in the devcontainer/CI where
buildx is included), an unreachable Docker daemon, a blocked Trivy scan, or a
malformed destination tag or expected image ID exits as setup failure before any
browser launch or cluster mutation. Run `make e2e-browser-build` and
`make e2e-browser-scan` separately to isolate build versus scan failures; the
`make test-e2e` stage labels show whether build, scan, or suite failed. A port
`9222` or `9223`
contention error means another service or E2E browser session owns the fixed
loopback CDP ports; stop that service and retry, and do not remove a competing
container. Cleanup failures report the owned container name without masking the
primary error; inspect and remove only that `ck-train-e2e-browser-*` container.
Raw browser logs and CDP URLs are intentionally not published in reports or
uploaded artifacts; use the sanitized errors and bounded captures for diagnosis.

---

## Commit Messages and Pull Request Titles

Commit subjects and pull request titles follow the Conventional Commits format
`type(scope): description`, for example
`fix(challenges): accept challenge directories behind symlinks in path checks`.

- Choose a type that matches the change, such as `feat`, `fix`, `docs`, `test`,
  `refactor`, `chore` or `ci`, and a scope that names the affected area, for
  example `challenges`, `kube`, `e2e`, `workflow`, `deps` or `devcontainer`.
- Write the description in English as a short imperative clause with a
  lower-case first letter and no trailing period.
- Mark a breaking change with `!` after the type or scope, or with a
  `BREAKING CHANGE: <description>` footer separated from the body by a
  blank line.
- Use the same format for pull request titles. A merged pull request lands on
  `main` as one commit whose subject is the pull request title followed by the
  pull request number in parentheses, so a conventional pull request title keeps
  the history on `main` conventional as well.
- Reference the related issue in the pull request description, for example
  `Closes #12`.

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

Each eligible major update gets its own pull request per dependency.
Renovate groups minor and patch updates by topic. The weekly run can open
all eligible pull requests in one pass because both the hourly and concurrent
Renovate PR limits are disabled.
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
  digest, excluding the browser base image.
- **Individual tools** — one group each for `govulncheck`, `arbitre`,
  `golangci-lint`, `tilt`, `helm`, `act`, `vim`, `jq`, and `trivy`, each driven
  by its `mise.toml` pin.
- **Browser** — the `browser` group for the `chromedp/headless-shell` base pin
  and digest in `internal/e2e/browser.Dockerfile`, scoped by the existing
  `dockerfile` manager to that file and package so it stays outside the broad
  `devcontainer-images` group.
- **Renovate engine** — its own group for the `npm:renovate` pin in
  `mise.toml`.

For indirect Go dependencies, Renovate skips major updates to
`go.yaml.in/yaml/v2`, `go.yaml.in/yaml/v3`, and `gopkg.in/evanphx/json-patch.v4`.
This lets Kubernetes libraries choose when to migrate their imports. Minor
and patch updates remain enabled. The project's direct YAML v4 dependency
follows the regular Go module rules.

For major updates in both Go module groups, `gomodUpdateImportPaths` lets
Renovate rewrite versioned imports in Go source files before running
`go mod tidy`. The workflow uses `actions/setup-go` to select the Go version
from `go.mod` and add `$(go env GOPATH)/bin` to `PATH`. The workflow passes
that directory as `GOBIN` through `RENOVATE_CUSTOM_ENV_VARIABLES` so
`go install` places the migration tool on `PATH` even when Renovate sets
its own `GOPATH`. Renovate installs
`github.com/marwan-at-work/mod` at the version pinned by `constraints.gomodMod`
in `renovate.json` when it needs to migrate imports.

Review each major update for API changes and compatibility with related
modules. Indirect dependencies may still need an upstream migration.
Minor and patch updates continue to share `renovate/go-modules` or
`renovate/kubernetes-modules`.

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
Dockerfile digest updates (including the browser base digest) and the
docker-in-docker feature may be proposed with a warning when no release
timestamp is available; all other updates require a release timestamp.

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

The E2E browser base is pinned directly in
`internal/e2e/browser.Dockerfile` on the `FROM` line as
`chromedp/headless-shell:<four-part tag>@sha256:<digest>`. Renovate's existing
`dockerfile` manager proposes tag and digest updates for that `FROM` line; a
scoped `browser` package rule matches only `internal/e2e/browser.Dockerfile`
and `chromedp/headless-shell`, while the broad `devcontainer-images` rule
excludes that package so browser updates stay in their own topic pull request.
No custom `chrome-for-testing` datasource or regex manager is configured. The
loopback-only proxy and Chromium flags live in the repository-owned
`internal/e2e/browser-entrypoint.sh`, so a base tag/digest update does not
trigger or require an upstream script checksum patch. For browser updates,
review the base release, run `make e2e-browser-build` and
`make e2e-browser-scan`, and confirm the derived image installs the owned
entrypoint and scans with zero fixable HIGH/CRITICAL findings. Trivy is pinned
as `aqua:aquasecurity/trivy = "0.77.0"` in `mise.toml` with a matching Renovate
group. No `ffmpeg` dependency or group is configured because video capture uses
the Go standard library JPEG frame archive. GitHub Actions pins, including
`actions/upload-artifact` and the `e2e` job's `mise-action` step, are grouped by
the `github-actions` topic. Validate configuration changes with
`renovate-config-validator --strict --no-global renovate.json`; verify a clean
`mise install` after updating pins.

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
│   ├── e2e/              # Opt-in GoDog CLI/browser playability suite
│   │   ├── browser.Dockerfile # Derived loopback-only container browser image
│   │   ├── browser-entrypoint.sh # Owned loopback socat + headless-shell entrypoint
│   │   └── features/     # Gherkin feature files (playability/)
│   ├── integration/      # Opt-in basic-workload test command
│   ├── kube/             # kubectl runner, verifier, cluster manager
│   └── progress/         # Local progress persistence
├── challenges/           # Challenge content packages
│   ├── basic-workload/
│   ├── broken-deployment/
│   ├── broken-image/
│   ├── broken-service-selector/
│   └── rbac-service-account/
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
   ├── hints/                 # Optional: for file-backed hints
   │   ├── level1.md
   │   └── level2.md
   └── solution/
       └── solution.yaml
   ```

   Hint Markdown files are required only for file-backed hints. Multilingual
   packages can place hint Markdown inline in `hints[].textI18n` and omit the
   `hints/` directory.

3. Write `challenge.yaml` following the schema in [docs/challenge-format.md](challenge-format.md).
   Include the exact schema identity values `apiVersion: cktrain.dev/v1alpha1`,
   `kind: Challenge`, and `spec.cluster: kind`; the loader rejects missing or
   unsupported values with field-specific errors.

4. Restart the server (or let Tilt pick up the change). The new challenge
   appears automatically in the list view.

5. Include a GoDog E2E test for every new scenario in the same change. Follow
   [basic-workload.feature](../internal/e2e/features/playability/basic-workload.feature)
   under `internal/e2e/features/playability/`. Use one `@paired-playability`
   Scenario Outline per solution path with exactly one CLI and one GUI example.
   Start each independently, list the checks that pass before solving, run the
   same ordered commands in both channels and verify that all checks pass.

6. Run `go test ./...` to check that each challenge ID has a paired test.
   Run `make test-e2e` in the devcontainer to confirm both channels can solve
   every scenario. See the [E2E setup](#e2e-playability-suite) for details.

Challenges that reuse existing checks and supported fixtures require no Go changes.

---

## Extending the Verifier

To add a new check type:

1. Add any new fields to `Check` in [internal/challenges/types.go](../internal/challenges/types.go), or reuse an existing field such as `labels`.
2. Register and validate the type in `validateCheck` in [internal/challenges/loader.go](../internal/challenges/loader.go) so challenge packages using it load and malformed checks are rejected.
3. Add a new `case` in the `evaluate` switch in [internal/kube/verifier.go](../internal/kube/verifier.go) and validate the check configuration before any cluster call.
4. Use the `check` in a `challenge.yaml` to exercise it.
5. Add `Verify` tests in [internal/kube/verifier_verify_test.go](../internal/kube/verifier_verify_test.go) using the shared `client-go/dynamic/fake` helpers, static RESTMapper and reusable fixtures; cover success, mismatches, missing resources and API errors.

---

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `CKTRAIN_DEFAULT_LOCALE` | `en` | Default language (`en` or `de`) when neither the browser nor the user selects one |
| `CKTRAIN_KIND_CLUSTER` | `<repo-directory>-kind` | Kind cluster name used by Tilt, Make, the app, and the E2E suite; must match `[A-Za-z0-9._-]+` |
| `KIND_CLUSTER_NAME` | unset | Direct Make/Tilt override with higher precedence than `CKTRAIN_KIND_CLUSTER`; must match `[A-Za-z0-9._-]+` |
| `E2E_CONCURRENCY` | `1` | Maximum active E2E Examples across all features; positive integer |
| `E2E_BROWSER_CONCURRENCY` | `E2E_CONCURRENCY` | Maximum active GUI Examples; positive integer, capped at `E2E_CONCURRENCY` |
| `E2E_PARALLEL_CHANNELS` | `false` | `true` runs paired CLI and GUI rows independently in channel-suffixed namespaces; `false` keeps CLI → GUI sequencing |
| `E2E_SCREENSHOTS` | `on-failure` | Screenshot capture mode: `on-failure`, `always`, or `off` |
| `E2E_VIDEO` | `off` | GUI frame-archive capture mode: `off`, `on-failure`, or `always` |
| `CKTRAIN_E2E_REUSE_ONLY` | `0` | `1` reuses an existing kind cluster and never creates one; `0` allows creation only after confirmed absence |
| `CKTRAIN_E2E_LIVE` | unset | Set to `1` to opt in to `TestLivePlayability` via `go test`; `make test-e2e` runs the suite directly |
| `E2E_ARTIFACT_DIR` | `<repo>/artifacts/e2e` | Writable directory for published E2E artifacts; `/artifacts/e2e/` is git-ignored |
| `CKTRAIN_E2E_BROWSER_IMAGE` | `ck-train-e2e-browser:local` | Validated local destination tag for the repository-controlled derived browser image build; must be `<repository>:<tag>` without digest or registry |
| `CKTRAIN_E2E_BROWSER_IMAGE_ID` | unset | Optional `sha256:` immutable image ID equality constraint for the Go browser gate; build and Trivy scan still always run (a matching ID cannot skip them), and mismatch blocks before scan or suite |

`CKTRAIN_E2E_BROWSER_IMAGE` is only a destination tag for the repository-built
derived image; prebuilt arbitrary image references are not accepted. The suite
entry path validates shared options and prerequisites and discovers/validates
the suite features and fixtures first; standalone browser modes validate the
shared options and prerequisites but do not inspect the suite feature tree.
For default-channel GUI suites, the entry path then validates browser
prerequisites and runs the three stages: stage 1/3 builds the derived image,
captures the immutable image ID, resolves the tag once, requires an exact
match, and prints that ID; stage 2/3 resolves the destination tag again,
requires it to still resolve to that built ID, inspects and scans that
immutable ID exactly once, and prints the scanned ID; stage 3/3 launches only
that scanned ID with `--pull=never`.
Standalone modes validate the shared and browser prerequisites and return after
their selected operation: `--browser-build` builds and validates the derived
image and prints its immutable ID, then returns before scanning or running the
suite; `--browser-scan` resolves the local destination tag, inspects and scans
that immutable image ID once, and prints the scanned ID, then returns without
building or running the suite. Default-channel CLI-only suites skip the browser
prerequisites, build, and scan. `CKTRAIN_E2E_BROWSER_IMAGE_ID` is never a
bypass: the default-channel GUI suite gate still builds and scans and only adds
an equality check against the built ID, standalone modes still run their
selected build or scan with the same equality check, and the live harness
applies the same constraint. Make's cluster-name precedence is
`KIND_CLUSTER_NAME`, then `CKTRAIN_KIND_CLUSTER`, then `<repo-directory>-kind`
with fallback `ck-train-kind` when the derived name is invalid.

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
  `act`, `helm`, `vim`, `jq`, `arbitre`, `aqua:aquasecurity/trivy`, and Renovate
  (`npm:renovate` with its mise-managed Node runtime). The final stage links
  installed commands into `/usr/local/bin`, ahead of the mise shims on the
  image's default `PATH`, including `/usr/local/bin/trivy`. Interactive shells
  also initialize Homebrew, which prepends Homebrew's directories, while
  `/usr/local/bin` stays ahead of the mise shims. The links allow commands to
  run outside the workspace without a project configuration and let the
  restricted exam terminal's `kubectl` and `vim` wrappers invoke their installed
  executables directly. The Go version in `mise.toml` matches the `go` directive
  in `go.mod`, and Go is installed in the user's `mise` data directory rather
  than through Homebrew.
- The `dev-base` apt step installs only the base development packages
  (`build-essential`, `curl`, `file`, `git`, `procps`); the E2E browser runs in
  its own derived container image rather than in the devcontainer image.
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
