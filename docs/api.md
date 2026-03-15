# HTTP API Reference

The `ck-train` server exposes a minimal REST API alongside its HTML pages.
All API endpoints are prefixed with `/api/`. JSON is used for request and
response bodies where applicable.

Base URL (local development): `http://localhost:8080`

For all mutating `POST` endpoints and the progress-tracking hint/solution `GET`
endpoints, the server requires a trusted loopback browser origin. `Origin`
must resolve to the same local loopback host/port/scheme as the request; if
`Origin` is absent, a same-origin loopback `Referer` is accepted as fallback.
Requests without a trusted browser origin are rejected with `403` and
`{ "ok": false, "error": "trusted same-origin request required" }`.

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
| `403` | Missing or untrusted browser origin (`Origin` / `Referer`) |
| `200` | Setup applied successfully |
| `404` | Challenge ID not found |
| `502` | `kubectl apply` failed |
| `500` | Progress store write failed |

---

### Reset a Challenge

Tears down existing cluster state for the challenge (runs `kubectl delete` for
all reset manifests) and then re-applies `reset.apply` when present. If
`reset.apply` is empty, the server falls back to `setup.apply`.

The reset call records a new reset attempt (`startedAt` is refreshed) and clears
only the last verification snapshot (`lastCheckedAt`, `lastResults`). Existing
progress markers like `hintLevel`, `solutionViewed`, and `solvedAt` are kept.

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
  "solved": false,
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
	  "detail": "erwartet 3, gefunden 1"
    }
  ]
}
```

**Result object fields**

| Field | Type | Description |
|-------|------|-------------|
| `solved` | bool | Whether all checks passed |
| `id` | string | Check ID from `challenge.yaml` |
| `type` | string | Check type (see [Check Types](challenge-format.md#check-types)) |
| `message` | string | Human-readable description |
| `passed` | bool | Whether the check succeeded |
| `detail` | string | Optional failure reason |

`403` is returned when the request does not present a trusted same-origin
`Origin` or `Referer` header.

---

### Get a Hint

Returns a JSON wrapper containing the Markdown content of a specific hint level.

```
GET /api/challenges/{id}/hints/{level}
```

**Path parameters**

| Parameter | Type | Description |
|-----------|------|-------------|
| `id` | string | Challenge ID |
| `level` | int | 1-based hint index |

**Response — success (`200`)**

```json
{
  "ok": true,
  "level": 1,
  "title": "Namespace und Deployment",
  "content": "## Namespace und Deployment\n...Markdown content..."
}
```

`403` is returned when the request does not present a trusted same-origin
`Origin` or `Referer` header.

**Response — error**

| Status | Condition |
|--------|-----------|
| `400` | Hint level is not a positive integer |
| `403` | Missing or untrusted browser origin (`Origin` / `Referer`) |
| `404` | Challenge or hint level not found |
| `500` | Progress store write failed |

---

### Get Solution

Returns a JSON wrapper containing the YAML content of the reference solution file.

```
GET /api/challenges/{id}/solution
```

**Path parameters**

| Parameter | Description |
|-----------|-------------|
| `id` | Challenge ID |

**Response — success (`200`)**

```json
{
  "ok": true,
  "content": "apiVersion: apps/v1\nkind: Deployment\n..."
}
```

`403` is returned when the request does not present a trusted same-origin
`Origin` or `Referer` header.

**Response — error**

| Status | Condition |
|--------|-----------|
| `403` | Missing or untrusted browser origin (`Origin` / `Referer`) |
| `404` | Challenge ID not found |
| `500` | Reading the solution or writing progress failed |

---

### Open Terminal (WebSocket)

Upgrades the connection to a WebSocket and spawns a sandboxed bash PTY for
the given challenge. Only same-origin and localhost origins are permitted.

```
GET /api/challenges/{id}/terminal
Upgrade: websocket
```

**WebSocket message protocol**

Client messages are JSON-encoded. Server output is streamed as raw PTY bytes.

*Client → server:*

```json
{ "type": "input", "data": "kubectl get pods\n" }
```

```json
{ "type": "resize", "cols": 120, "rows": 30 }
```

*Server → client:*

- Binary WebSocket frames containing the PTY output stream.
- Some startup and error messages may be sent as text frames.

The connection is closed by the server when the shell process exits.

---

## Cluster API

### Get Cluster Status

Returns the computed cluster/tooling status used by the UI.

```
GET /api/cluster/status
```

**Response — success (`200`)**

```json
{
  "ok": true,
  "status": {
    "kindClusterName": "ck-train-kind",
    "kubectlAvailable": true,
    "kindAvailable": true,
    "currentContext": "kind-ck-train-kind",
    "clusterReachable": true,
    "kindClusterExists": true,
    "message": ""
  }
}
```

**Response — cluster unreachable**

```json
{
  "ok": true,
  "status": {
    "kindClusterName": "ck-train-kind",
    "kubectlAvailable": true,
    "kindAvailable": true,
    "currentContext": "kind-ck-train-kind",
    "clusterReachable": false,
    "kindClusterExists": true,
    "message": "kubectl [cluster-info] fehlgeschlagen: ..."
  }
}
```

---

### Create kind Cluster

Creates a kind cluster named by `$CKTRAIN_KIND_CLUSTER`.
If unset, the default is `<repo-directory>-kind` (falling back to
`ck-train-kind` when the current directory cannot be determined).
When `.devcontainer/kindconfig.yaml` exists, it is used automatically unless `$CKTRAIN_KIND_CONFIG` overrides it.

```
POST /api/cluster/kind/create
```

**Response**

```json
{
  "ok": true,
  "message": "Kind-Cluster \"ck-train-kind\" wurde erstellt",
  "status": {
    "kindClusterName": "ck-train-kind",
    "kubectlAvailable": true,
    "kindAvailable": true,
    "currentContext": "kind-ck-train-kind",
    "clusterReachable": true,
    "kindClusterExists": true,
    "message": ""
  }
}
```

---

### Delete kind Cluster

Deletes the configured kind cluster (`$CKTRAIN_KIND_CLUSTER`).

```
POST /api/cluster/kind/delete
```

**Response**

```json
{
  "ok": true,
  "message": "Kind-Cluster \"ck-train-kind\" wurde geloescht",
  "status": {
    "kindClusterName": "ck-train-kind",
    "kubectlAvailable": true,
    "kindAvailable": true,
    "currentContext": "",
    "clusterReachable": false,
    "kindClusterExists": false,
    "message": ""
  }
}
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
| `403` | Forbidden — trusted same-origin request required |
| `404` | Resource not found |
| `500` | Internal server error |
| `502` | Bad Gateway — downstream tool (kubectl / kind) failed |
