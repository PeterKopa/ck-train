# Architecture

`ck-train` is a local Kubernetes exam trainer that runs real cluster labs against
a [kind](https://kind.sigs.k8s.io/) cluster. This document describes how the
application is structured and how its major components interact.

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
| `CKTRAIN_PROGRESS_FILE` | `.ck-train-progress.json` | Path to the progress file |
| `CKTRAIN_LOG_LEVEL` | `info` | slog log level (`debug`, `info`, `warn`, `error`) |

### `internal/app` — HTTP Layer

| File | Responsibility |
|------|----------------|
| `server.go` | Route registration, request handlers, logging middleware |
| `terminal.go` | WebSocket handler that spawns a sandboxed bash pty |
| `cluster.go` | Handlers for cluster status, kind create/delete |

Templates and static assets (CSS, xterm.js) are **embedded** into the binary
at compile time via `//go:embed`, so no separate file serving step is needed.

#### Logging Middleware

Every HTTP request is logged via Go's structured `slog` package. The log level
is automatically adjusted based on the response status:

- `< 400` → `INFO`
- `400–499` → `WARN`
- `≥ 500` → `ERROR`

#### In-Browser Terminal

Each challenge page can open an interactive terminal that runs inside the
server process. A WebSocket connection is upgraded and a PTY (`creack/pty`) is
allocated. The shell is a sandboxed `bash` instance:

- A temporary working directory is created per session.
- `PATH` is restricted to a custom tool directory that exposes wrappers for
       `kubectl`, `tee`, `ls`, `vim`/`vi` and a blocked `git` shim.
- The sandbox is cleaned up when the WebSocket connection is closed.

The WebSocket protocol uses JSON messages from client to server and streams raw
PTY output back to the browser:

| Type | Direction | Payload |
|------|-----------|---------|
| `input` | client → server | `data` (string) |
| `resize` | client → server | `cols`, `rows` (uint16) |

Server → client output is sent as WebSocket text or binary frames containing the PTY byte stream.

### `internal/challenges` — Challenge Model

| File | Responsibility |
|------|----------------|
| `types.go` | Go structs that mirror the `challenge.yaml` schema |
| `loader.go` | Reads all challenge directories, validates and populates a `Registry` |

The `Registry` provides O(1) lookup by challenge ID. The `Challenge.ResolvePath`
helper converts relative YAML paths to validated absolute paths inside the
challenge's `BaseDir` and rejects path escapes.

### `internal/kube` — Cluster Interaction

| File | Responsibility |
|------|----------------|
| `runner.go` | Runs `kubectl apply` and `kubectl delete` for setup/reset manifests |
| `verifier.go` | Uses `client-go` dynamic client to evaluate declarative checks |
| `cluster_manager.go` | Kind cluster lifecycle — create, delete, status |

#### Verifier

The verifier builds a `dynamic.Interface` plus a `RESTMapper` from the default
kubeconfig on startup. Each `Check` in a challenge is dispatched to a type-
specific evaluator:

| Check type | What is evaluated |
|------------|-------------------|
| `resource_exists` | Object can be fetched without 404 |
| `field_equals` | A dot-separated JSONPath field matches an expected value |
| `container_image` | A named container inside a pod template uses a specific image |
| `deployment_available` | `status.availableReplicas` ≥ `minAvailable` |
| `service_port` | A Service exposes a specific port (and optional target port) |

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
   ├──────────────────────►│                      │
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
   ├──────────────────────►│                       │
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
| `gopkg.in/yaml.v3` | YAML parsing for challenge files |
