# HTTP API Reference

The `ck-train` server exposes a minimal REST API alongside its HTML pages.
All API endpoints are prefixed with `/api/`. JSON is used for request and
response bodies where applicable.

Base URL (local development): `http://localhost:8080`

---

## Page Routes

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/` | Redirects to `/challenges` |
| `GET` | `/challenges` | Challenge list page (HTML) |
| `GET` | `/challenges/{id}` | Challenge detail page (HTML) |
| `GET` | `/static/*` | Embedded static assets (CSS, JS) |

---

## Challenge API

### Start a Challenge

Applies the challenge's setup manifests to the cluster and records the start
time in the progress store.

```
POST /api/challenges/{id}/start
```

**Path parameters**

| Parameter | Description |
|-----------|-------------|
| `id` | Challenge ID (e.g. `basic-workload`) |

**Response — success**

```json
{ "ok": true }
```

**Response — error**

```json
{ "ok": false, "error": "<message>" }
```

| Status | Condition |
|--------|-----------|
| `200` | Setup applied successfully |
| `404` | Challenge ID not found |
| `502` | `kubectl apply` failed |
| `500` | Progress store write failed |

---

### Reset a Challenge

Tears down existing cluster state for the challenge (runs `kubectl delete` for
all reset manifests) and then re-applies the setup manifests, putting the
cluster back to the initial state.

```
POST /api/challenges/{id}/reset
```

**Path parameters**

| Parameter | Description |
|-----------|-------------|
| `id` | Challenge ID |

**Response** — same shape as [Start a Challenge](#start-a-challenge).

---

### Verify a Challenge

Runs all declarative checks defined in the challenge against the live cluster
and returns per-check results.

```
POST /api/challenges/{id}/verify
```

**Path parameters**

| Parameter | Description |
|-----------|-------------|
| `id` | Challenge ID |

**Response — success (`200`)**

```json
{
  "ok": true,
  "results": [
    {
      "id": "namespace-exists",
      "type": "resource_exists",
      "message": "Namespace exam-basic exists.",
      "passed": true,
      "detail": ""
    },
    {
      "id": "deployment-replicas",
      "type": "field_equals",
      "message": "Deployment has exactly 3 replicas.",
      "passed": false,
      "detail": "expected 3, found 1"
    }
  ]
}
```

**Result object fields**

| Field | Type | Description |
|-------|------|-------------|
| `id` | string | Check ID from `challenge.yaml` |
| `type` | string | Check type (see [Check Types](challenge-format.md#check-types)) |
| `message` | string | Human-readable description |
| `passed` | bool | Whether the check succeeded |
| `detail` | string | Optional failure reason |

---

### Get a Hint

Returns the raw Markdown content of a specific hint level.

```
GET /api/challenges/{id}/hints/{level}
```

**Path parameters**

| Parameter | Type | Description |
|-----------|------|-------------|
| `id` | string | Challenge ID |
| `level` | int | 1-based hint index |

**Response — success (`200`)**

```
Content-Type: text/plain

## Namespace and Deployment
...Markdown content...
```

**Response — error**

| Status | Condition |
|--------|-----------|
| `404` | Challenge or hint level not found |

---

### Get Solution

Returns the YAML content of the reference solution file.

```
GET /api/challenges/{id}/solution
```

**Path parameters**

| Parameter | Description |
|-----------|-------------|
| `id` | Challenge ID |

**Response — success (`200`)**

```
Content-Type: text/plain

apiVersion: apps/v1
kind: Deployment
...
```

---

### Open Terminal (WebSocket)

Upgrades the connection to a WebSocket and spawns a sandboxed bash PTY for
the given challenge. Only same-origin and localhost origins are permitted.

```
GET /api/challenges/{id}/terminal
Upgrade: websocket
```

**WebSocket message protocol**

All messages are JSON-encoded.

*Client → server:*

```json
{ "type": "input", "data": "kubectl get pods\n" }
```

```json
{ "type": "resize", "cols": 120, "rows": 30 }
```

*Server → client:*

```json
{ "type": "output", "data": "NAME   READY   STATUS\n..." }
```

The connection is closed by the server when the shell process exits.

---

## Cluster API

### Get Cluster Status

Returns whether the kind cluster is reachable and which nodes are ready.

```
GET /api/cluster/status
```

**Response — success (`200`)**

```json
{
  "ok": true,
  "reachable": true,
  "nodes": [
    { "name": "ck-train-control-plane", "ready": true }
  ]
}
```

**Response — cluster unreachable**

```json
{
  "ok": false,
  "reachable": false,
  "error": "dial tcp: connection refused"
}
```

---

### Create kind Cluster

Creates a new kind cluster named `ck-train`.

```
POST /api/cluster/kind/create
```

**Response**

```json
{ "ok": true }
```

---

### Delete kind Cluster

Deletes the `ck-train` kind cluster.

```
POST /api/cluster/kind/delete
```

**Response**

```json
{ "ok": true }
```

---

## Error Conventions

All API error responses follow this structure:

```json
{ "ok": false, "error": "<human-readable message>" }
```

The HTTP status code reflects the error category:

| Status | Meaning |
|--------|---------|
| `400` | Bad request / invalid input |
| `404` | Resource not found |
| `500` | Internal server error |
| `502` | Bad Gateway — downstream tool (kubectl / kind) failed |
