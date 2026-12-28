# Architecture

`ck-train` is a local Kubernetes exam trainer that runs real cluster labs against
a [kind](https://kind.sigs.k8s.io/) cluster. This document describes how the
application is structured and how its major components interact.

`ck-train` is designed for local, single-user training with the server bound to
a loopback address (`localhost`, `127.0.0.1`, or `::1`). Browser-origin checks
on protected HTTP endpoints and the terminal WebSocket are CSRF mitigations, not
authentication: a local process or user in the same network namespace can
connect with a matching loopback `Origin`. The terminal's restricted shell and
editor wrappers are learning guardrails, not OS-level isolation; they do not
create a separate UID, filesystem, or namespace boundary. Use the app and its
cluster in a trusted devcontainer or local account, and keep challenge content
to reviewed operational input.

---

## High-Level Overview

```
          Browser
             │  HTTP / WebSocket
             ▼
   ┌──────────────────────┐
   │   HTTP Server        │  internal/app/server.go
   │   (Go net/http)      │
   └──────┬───────────────┘
          │
   ┌──────▼───────────────────────────────────┐
   │  Challenge Registry                      │  internal/challenges/
   │  (loads challenge.yaml from disk)        │
   └──────────────────────────────────────────┘
          │                          │
   ┌──────▼──────────┐   ┌──────────▼────────┐
   │  kube.Runner    │   │  kube.Verifier     │
   │  kubectl apply/ │   │  client-go dynamic │
   │  delete         │   │  resource checks   │
   └──────┬──────────┘   └────────────────────┘
          │
   ┌──────▼──────────┐
   │  kind Cluster   │
   └─────────────────┘
          │
   ┌──────▼──────────────────┐
   │  progress.Store         │  internal/progress/store.go
   │  (.ck-train-progress.json) │
   └─────────────────────────┘
```

The application is intentionally Go-centric with a minimal browser footprint:
HTML is rendered by Go templates, and the only JavaScript is for the embedded
xterm.js terminal and a thin UI layer.

---

## Module Breakdown

### `cmd/ck-train` — Entry Point

`main.go` reads environment variables and wires up the server:

| Environment variable | Default | Description |
|----------------------|---------|-------------|
| `CKTRAIN_ADDR` | `127.0.0.1:8080` | Listen address |
| `CKTRAIN_CHALLENGES_DIR` | `challenges` | Path to the challenge directory |
| `CKTRAIN_DEFAULT_LOCALE` | `en` | Default language (`en` or `de`) used when neither the user nor the browser selects one |
| `CKTRAIN_PROGRESS_FILE` | `.ck-train-progress.json` | Path to the progress file |
| `CKTRAIN_LOG_LEVEL` | `info` | slog log level (`debug`, `info`, `warn`, `error`) |

### `internal/app` — HTTP Layer

| File | Responsibility |
|------|----------------|
| `locale.go` | [Language selection](api.md#language-selection), preference cookie and per-request challenge display text selected from translation maps, using the negotiated locale and then `en` |
| `server.go` | Route registration, request handlers, logging, request IDs, and security headers |
| `origin.go` | Same-origin request-source checks for HTTP and WebSocket |
| `terminal.go` | WebSocket handler that spawns a restricted bash pty with a per-session training kubeconfig |
| `cluster.go` | Handlers for cluster status, kind create/delete |

Templates and static assets (CSS, xterm.js) are **embedded** into the binary
at compile time via `//go:embed`, so no separate file serving step is needed.

#### Logging, Request IDs, and Error Policy

Every HTTP request is logged via Go's structured `slog` package with a
server-generated request correlation ID, method, path, status, and duration.
The same ID is returned to clients in the `X-Request-ID` response header. The
log level is automatically adjusted based on the response status:

- `< 400` → `INFO`
- `400–499` → `WARN`
- `≥ 500` → `ERROR`

Client-facing JSON errors use a stable sanitized message plus the matching
`requestId`. Server logs record the request ID, operation, error type/category,
and safe classification metadata for command failures (binary, operation, exit
code, and stderr/stdout presence flags). Raw command stderr/stdout and
arbitrary error text are deliberately not logged to avoid leaking secrets.
HTML render errors return a generic `500` response.

Responses include `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`,
`Referrer-Policy: same-origin`, `Cross-Origin-Opener-Policy: same-origin`,
`Cross-Origin-Resource-Policy: same-origin`, and a nonce-based Content Security
Policy. Hint and solution handlers require `GET`, reject other methods
(including `HEAD`) with `405` before recording progress, and their responses
carry `Cache-Control: no-store`, including when the origin check rejects the
request.

#### In-Browser Terminal

Each challenge page can open an interactive terminal that runs inside the
server process. A WebSocket connection is upgraded and a PTY (`creack/pty`) is
allocated. Before acquiring a session slot, selecting a target snapshot, or
creating tool and sandbox directories, the handler validates the trusted
loopback request source (rejecting with `403` JSON `"trusted same-origin request
required"`) and the full standard WebSocket handshake requirements: `GET`,
HTTP/1.1 or later, `Connection` containing the `upgrade` token, `Upgrade`
containing the `websocket` token, `Sec-WebSocket-Version: 13`, and a valid
base64-encoded 16-byte `Sec-WebSocket-Key`. Malformed or non-upgrade handshake
requests receive `426` JSON `"websocket upgrade required"` with an `Upgrade:
websocket` response header. Pre-upgrade setup (target preflight, editor probe,
completion, and tool and sandbox creation) runs under a 10s context budget;
subprocess completion and editor probes use `WaitDelay` so inherited-pipe
cleanup stays bounded within that budget. Synchronous filesystem operations
follow OS scheduling rather than a strict wall-clock deadline. The browser
WebSocket connect timeout is 12s, slightly longer than that server setup
budget. The shell is a restricted `bash` instance with learning guardrails:

- A temporary working directory is created per session and used as `HOME`.
- `PATH` is restricted to a custom tool directory that exposes wrappers for
  `kubectl`, `tee`, `ls`, `whoami`, `vim`/`vi`, and a blocked `git` shim.
- Each session receives a server-controlled, non-writable training kubeconfig
  scoped to the intended kind cluster with no exec credential plugins. The
  `kubectl` wrapper rejects arguments that override the training kubeconfig or
  target — including `--kuberc`, `--proxy-url`, and `--as-user-extra`,
  normalized underscore and shorthand variants, grouped protected shorthands,
  and config-mutating commands — and fails closed on unrecognized options
  before the command and during completion handling. Flag scanning stops at
  `--`, preserving remote command arguments after it (for example
  `kubectl exec pod/web -- ls -s /tmp`), and value-taking shorthand flags are
  accounted for by subcommand so unambiguous forms such as
  `kubectl apply -fservice.yaml` and `kubectl apply -f service.yaml` are
  accepted. Ambiguous flag-boundary cases fail closed, including unknown
  value-taking options followed by `--` or a dash-prefixed token, and shorthand
  options whose value-taking behavior cannot be resolved before the command is
  known. Kubectl dispatches from the terminal wrapper and completion helper run
  with kuberc preferences disabled (`KUBERC=off`, `KUBECTL_KUBERC=false`).
- The sandbox directory, tool directory, training kubeconfig, PTY, and session
  slot are cleaned up when the session ends.

These restrictions are not OS-level isolation. The shell and editor processes
run with the server user's UID and can reach anything the OS permissions allow;
Vim's restricted mode (`-Z`) does not provide a filesystem boundary.

The WebSocket protocol uses JSON messages from client to server and streams raw
PTY output back to the browser:

| Type | Direction | Payload |
|------|-----------|---------|
| `input` | client → server | `data` (string) |
| `resize` | client → server | `cols`, `rows` (uint16) |

Server → client output is sent as WebSocket text or binary frames containing the
PTY byte stream. The handler limits concurrent terminal sessions, caps client
messages at 64 KiB, clamps resize requests, bounds writes with deadlines, and
uses ping/pong heartbeats with read deadlines to detect unresponsive clients.
Input delivery is bounded; when the input queue fills, the server terminates
the session and runs cleanup instead of silently discarding input. On normal
shell exit or PTY read end, the server uses one aggregate 2s drain budget
across PTY completion and WebSocket writer draining. It sends a normal
WebSocket close (code `1000`) only when draining completes within that budget;
otherwise bounded cleanup proceeds without the normal close frame. Cleanup
closes the connection, cleans up session resources, and releases the PTY and
session slot. Read deadlines remain reader-owned and are not used to bound
draining. Abnormal teardown paths (peer disconnect or unresponsive peer, input
queue overflow) keep bounded cleanup.

### `internal/challenges` — Challenge Model

| File | Responsibility |
|------|----------------|
| `types.go` | Go structs that mirror the `challenge.yaml` schema |
| `loader.go` | Reads all challenge directories, validates and populates a `Registry`, normalizes text after validation |
| `translations.go` | Detects translation maps, validates [required translations](challenge-format.md#translation-validation) and derives the English base values |

For each package the loader detects whether any translation map is present.
Multilingual packages validate every required locale before deriving values:
`en` is mandatory and `LoadDir` requires `de` as well. After validation, the
loader derives the in-memory legacy values from the `en` entry —
`metadata.title`, `spec.summary`, `spec.instructions`, hint titles, hint
bodies and check messages. A translation map takes precedence over a legacy
field, and a hint with complete inline `textI18n` needs no hint file.
Single-language packages keep their original text and have it mapped into `en`
at load time.

The `Registry` provides O(1) lookup by challenge ID. The `Challenge.ResolvePath`
helper converts relative YAML paths to validated absolute paths inside the
challenge's `BaseDir` and rejects path escapes.

### `internal/kube` — Cluster Interaction

| File | Responsibility |
|------|----------------|
| `runner.go` | Runs `kubectl apply` and `kubectl delete` for setup/reset manifests against a validated target snapshot |
| `verifier.go` | Uses `client-go` dynamic client bound to the operation's target snapshot to evaluate declarative checks |
| `cluster_manager.go` | Kind cluster lifecycle — create, delete, status |

#### Target Binding

Before mutating or verifying cluster state, each start, reset, or verify
operation resolves one validated target snapshot from the kubeconfig. The
snapshot requires the expected kind context (`kind-<cluster>`), the context's
cluster entry to match the intended kind cluster, and a reachable API server.
Start and reset use that single snapshot for every delete and apply step, and
progress is recorded only after all cluster operations succeed. Start, reset,
and verification requests therefore fail closed before cluster access when the
active context does not match the configured kind target.

Target validation covers kubeconfig selection and API reachability; it does not
establish provider provenance or independently attest that the API server is a
specific kind-managed process. The server does not keep an ambient cached
verifier between operations, so an external context switch cannot silently
retarget a later request. Kubectl commands dispatched by the runner use a
sanitized environment pinned to the target snapshot with ambient cluster
configuration removed and kuberc preferences disabled (`KUBERC=off`,
`KUBECTL_KUBERC=false`). Cluster status and tooling discovery use diagnostic
commands and are not validated challenge dispatches.

#### Verifier

The verifier builds a `dynamic.Interface` plus a `RESTMapper` from the
validated operation target snapshot. For `rbac_can_i`, the verifier resolves the
target through the `RESTMapper` and creates one `SubjectAccessReview` on the
cluster-scoped `authorization.k8s.io/v1` resource; the API server computes the
decision, so the verifier reads no Role or binding objects. Each `Check` in a
challenge is dispatched to a type-specific evaluator:

| Check type | What is evaluated |
|------------|-------------------|
| `resource_exists` | Object can be fetched without 404 |
| `field_equals` | A dot-separated JSONPath field matches an expected value |
| `container_image` | A named container inside a pod template uses a specific image |
| `deployment_available` | `status.availableReplicas` ≥ `minAvailable` |
| `pod_ready` | A Pod has a `Ready` condition with status `True` |
| `service_port` | A Service exposes a specific port (and optional target port) |
| `service_selector_matches` | A Service's `spec.selector` contains all expected label key/value pairs |
| `configmap_key_exists` | A ConfigMap contains a named key in `data` or `binaryData` |
| `secret_key_exists` | A Secret contains a named key in `data` |
| `rbac_can_i` | A SubjectAccessReview allows the subject to perform the verb on the resource |

Each result carries the canonical base check message from the challenge:
English for multilingual packages and the original message for single-language
packages. The HTTP layer persists that base message in new progress records and
localizes display text and saved results for known check IDs from the
translation maps; results for unknown check IDs retain their stored message.
See [language selection](api.md#language-selection).

### `internal/progress` — Progress Persistence

Progress is stored as a JSON file on disk. Each entry tracks:

- `startedAt`, `lastCheckedAt` and `solvedAt` timestamps
- `hintLevel` and `solutionViewed`
- `lastResults` from the most recent verification

The `Store` is load-on-startup / write-on-change with atomic file replacement
and no additional database dependency.

---

## Data Flow: Starting a Challenge

```
Browser                 Server                  Cluster
   │                       │                      │
   │  POST /api/{id}/start │                      │
   ├──────────────────────►│ validate kind target │
   │                       │  kubectl apply       │
   │                       │  setup manifests     │
   │                       ├─────────────────────►│
   │                       │  ◄──────────────────-│
   │                       │  progress.Start()    │
   │  200 OK {ok: true}    │                      │
   │◄──────────────────────┤                      │
```

## Data Flow: Verifying a Challenge

```
Browser                 Server                   Cluster
   │                       │                       │
   │  POST /api/{id}/verify│                       │
   ├──────────────────────►│ validate kind target  │
   │                       │  dynamic.Get() ×N     │
   │                       ├──────────────────────►│
   │                       │◄──────────────────────┤
   │  200 OK [{check...}]  │                       │
   │◄──────────────────────┤                       │
```

---

## Dependency Graph

```
cmd/ck-train
└── internal/app
    ├── internal/challenges
    ├── internal/kube
    └── internal/progress
```

Key external dependencies:

| Package | Purpose |
|---------|---------|
| `k8s.io/client-go` | Kubernetes API access (dynamic client, kubeconfig) |
| `k8s.io/apimachinery` | Kubernetes object types and REST mapper |
| `gorilla/websocket` | WebSocket upgrade for the terminal |
| `creack/pty` | PTY allocation for the in-browser shell |
| `go.yaml.in/yaml/v4` | YAML parsing for challenge files |
