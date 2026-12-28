# HTTP API Reference

The `ck-train` server exposes a minimal REST API alongside its HTML pages.
All API endpoints are prefixed with `/api/`. JSON is used for request and
response bodies where applicable.

Base URL (local development): `http://localhost:8080`

## Trust Model and Origin Policy

This API is for local, single-user training with the server bound to a loopback
address. Loopback binding and origin checks provide browser CSRF protection,
not authentication: any local process or user in the same network namespace can
send a matching loopback `Origin`. Use a dedicated or disposable kind cluster
and keep shared deployments behind separate authentication and access controls.

For all `POST` endpoints, the progress-tracking hint/solution `GET` endpoints,
and the terminal WebSocket upgrade, the server requires a trusted loopback
browser source:

- A non-empty `Origin` is evaluated first. If it does not match, the request is
  rejected even when a `Referer` would match.
- If `Origin` is absent or empty, a non-empty `Referer` is used as fallback.
- If both are absent or empty, the request is rejected with `403` and
  `{ "ok": false, "error": "trusted same-origin request required", "requestId": "<id>" }`.
- The source URL must use the same `http`/`https` scheme as the request, a
  loopback hostname (`localhost`, `127.0.0.1`, or `::1`), and the same port as
  the request after default-port normalization (`80` for `http`, `443` for
  `https`). Loopback aliases are equivalent when scheme and port match.
- The request `Host` itself must also be a loopback host.

Examples for a request to `http://127.0.0.1:8080`:

| Header | Result |
|--------|--------|
| `Origin: http://localhost:8080` | Accepted (loopback alias, same scheme/port) |
| `Origin: http://127.0.0.1:8080` | Accepted (same host/scheme/port) |
| `Origin: http://localhost:9090` | Rejected (port mismatch) |
| `Origin: https://localhost:8080` | Rejected (scheme mismatch) |
| `Origin: http://example.com:8080` | Rejected (non-loopback source) |
| `Origin: null` | Rejected (no valid loopback host) |
| No `Origin`; `Referer: http://localhost:8080/challenges/basic-workload` | Accepted (same-origin fallback) |

The WebSocket upgrade uses this same loopback-equivalence policy.

---

## Request IDs, Errors, and Response Policy

The server generates a request correlation ID for each request and returns it
in the `X-Request-ID` response header, including on error responses. JSON error
bodies include the matching `requestId`. Client-supplied values are not relied
on for correlation.

All JSON error responses use a stable client-facing `error` message:

```json
{ "ok": false, "error": "<stable message>", "requestId": "<id>" }
```

Client errors are sanitized and omit raw command output and internal error text.
Server logs record the request ID, operation, error type/category, and safe
classification metadata for command failures (such as binary, operation, exit
code, and stderr/stdout presence flags). Raw stderr/stdout and arbitrary error
text are deliberately not logged to avoid leaking secrets.

Responses also include these browser headers:

| Header | Value |
|--------|-------|
| `X-Content-Type-Options` | `nosniff` |
| `X-Frame-Options` | `DENY` |
| `Referrer-Policy` | `same-origin` (preserves same-origin `Referer` fallback) |
| `Cross-Origin-Opener-Policy` | `same-origin` |
| `Cross-Origin-Resource-Policy` | `same-origin` |
| `Content-Security-Policy` | `default-src 'self'; script-src 'self' 'nonce-<nonce>'; style-src 'self' 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'` |

External scripts are same-origin and inline scripts require the per-response
nonce. Inline styles remain allowed for UI compatibility; tightening
`style-src` requires verifying the rendered pages without inline styles.
`connect-src 'self'` covers same-origin WebSocket connections.

Hint and solution responses set `Cache-Control: no-store`, including when the
origin check rejects the request.

---

## Page Routes

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/` | Redirects to `/challenges` |
| `GET` | `/challenges` | Challenge list page (HTML) |
| `GET` | `/challenges/{id}` | Challenge detail page (HTML) |
| `GET` | `/static/*` | Embedded static assets (CSS, JS) |

---

### Language selection

Select **DE** or **EN** on the challenge list or on a challenge page, or visit
`/challenges?lang=de` or `/challenges/basic-workload?lang=en`.
The server negotiates the request language as the first enabled language in
this order:

1. An explicit `lang` query value.
2. The `cktrain_lang` cookie.
3. The browser's `Accept-Language` preferences, ordered by quality.
   Regional tags such as `de-AT` select their base language.
4. `CKTRAIN_DEFAULT_LOCALE`.
5. English.

For each challenge display field, the server selects the negotiated locale
entry, then `en`, from the translation map. For single-language packages, the
`en` entry contains the original wording, which is not necessarily English. An
unsupported `lang` query value does not force English: an enabled cookie, an
accepted browser language or the configured default can still determine the
selected locale.

The application supports German and English. Go callers can restrict
`Config.EnabledLocales` to English. English is always enabled.
Only a valid explicit choice on a page GET sets the one-year, site-wide,
HTTP-only, SameSite=Lax cookie. The cookie always carries the Secure flag;
the supported browsers (Chrome, Firefox, Edge and Safari 27 and newer) accept
Secure cookies on plain-HTTP loopback, so the choice persists there too. An
unsupported choice leaves the cookie unchanged. Localized responses use
`Content-Language` and vary by cookie and browser language.

Switching reloads the same page. This opens a fresh terminal on a detail
page, removes temporary terminal files and preserves the challenge ID,
manifests and stored progress. New verification records store the canonical
base message — English for multilingual packages and the original message for
single-language packages; the server persists the raw result before localizing
the API response, and challenge pages localize saved results by check ID when
they render. If the challenge no longer defines a saved result's check ID, the
page displays the stored message. Existing progress files need no migration.
Low-level verifier diagnostics and command output retain their original wording
in the API responses. For display, the English UI additionally translates the
known verifier diagnostics and German cluster messages client-side, and the
German UI translates the English cluster reachability message
client-side.

## Challenge API

### Start a Challenge

Applies the challenge's setup manifests to the cluster and records the start
time in the progress store. The configured kind target is validated before the
apply; a target mismatch or validation error fails closed without cluster
mutation.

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
{ "ok": false, "error": "<message>", "requestId": "<id>" }
```

| Status | Condition |
|--------|-----------|
| `403` | Missing or untrusted browser origin (`Origin` / `Referer`) |
| `200` | Setup applied successfully |
| `404` | Challenge ID not found |
| `502` | Kind target validation or `kubectl apply` failed |
| `500` | Progress store write failed |

---

### Reset a Challenge

Tears down existing cluster state for the challenge (runs `kubectl delete` for
all reset manifests) and then re-applies `reset.apply` when present. If
`reset.apply` is empty, the server falls back to `setup.apply`.

The reset call records a new reset attempt (`startedAt` is refreshed) and clears
only the last verification snapshot (`lastCheckedAt`, `lastResults`). Existing
progress markers like `hintLevel`, `solutionViewed`, and `solvedAt` are kept.
The kind target is validated once for the operation and the same target
snapshot is used for both the delete and apply steps.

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

Validates the configured kind target and runs all declarative checks defined
in the challenge against that target, returning per-check results. A target
mismatch or validation error fails closed without verification.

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
| `message` | string | Human-readable description from the check's `messageI18n`, using the negotiated locale and then `en` |
| `passed` | bool | Whether the check succeeded |
| `detail` | string | Optional failure reason |

The response localizes `message`; the progress record stores the canonical base
message (English for multilingual packages, the original message for
single-language packages).

**Response — error**

| Status | Condition |
|--------|-----------|
| `403` | Missing or untrusted browser origin (`Origin` / `Referer`) |
| `404` | Challenge ID not found |
| `500` | Progress store write failed |
| `502` | Kind target validation or cluster access failed |

`403` uses the stable error envelope with a matching `requestId`.

---

### Get a Hint

Returns the localized title and Markdown content of a specific hint level.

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

Hint titles and Markdown content are selected from translation maps populated
at load time. Single-language hint files are read during loading; subsequent
file edits, removal or unreadable files do not affect the loaded hint response
or trigger a request-time `500`. A whitespace-only body produces empty content.
Response fields, level validation, missing-hint handling and progress recording
are unchanged; progress failures return `500 progress update failed`.

`403` is returned when the request does not present a trusted same-origin
`Origin` or `Referer` header. `GET` is required; other methods, including
`HEAD`, return `405` without recording progress. Hint responses set
`Cache-Control: no-store`, including on rejected requests.

**Response — error**

| Status | Condition |
|--------|-----------|
| `400` | Hint level is not a positive integer |
| `403` | Missing or untrusted browser origin (`Origin` / `Referer`) |
| `404` | Challenge or hint level not found |
| `405` | Method other than `GET` |
| `500` | Progress store write failed |

---

### Get Solution

Returns the shared YAML manifest in `content`. When the challenge provides
a translated explanation, the response also includes `explanation`.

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
  "content": "apiVersion: apps/v1\nkind: Deployment\n...",
  "explanation": "The Deployment is available with two ready replicas."
}
```

The response includes `explanation` only when `explanationI18n` supplies
non-blank text in the negotiated locale or `en`, in that order. The manifest
stays file-backed.

`403` is returned when the request does not present a trusted same-origin
`Origin` or `Referer` header. `GET` is required; other methods, including
`HEAD`, return `405` without recording progress. Solution responses set
`Cache-Control: no-store`, including on rejected requests.

**Response — error**

| Status | Condition |
|--------|-----------|
| `403` | Missing or untrusted browser origin (`Origin` / `Referer`) |
| `404` | Challenge ID not found |
| `405` | Method other than `GET` |
| `500` | Reading the solution or writing progress failed |

---

### Open Terminal (WebSocket)

Upgrades the connection to a WebSocket and spawns a restricted bash PTY for
the given challenge. The upgrade uses the [same loopback-equivalence origin
policy](#trust-model-and-origin-policy): the request source must be a trusted
loopback `Origin`/`Referer` with matching scheme and normalized port. The
handler validates the trusted request source first, rejecting with `403` and
JSON `"trusted same-origin request required"`, and then validates the full
standard WebSocket handshake before acquiring a session slot, target snapshot,
or creating tool and sandbox directories:

- `GET` method and HTTP/1.1 or later.
- `Connection` containing the `upgrade` token and `Upgrade` containing the
  `websocket` token (case-insensitive token matching).
- `Sec-WebSocket-Version: 13`.
- A valid base64-encoded 16-byte `Sec-WebSocket-Key`.

Malformed or non-upgrade handshake requests before setup receive `426` with
JSON `"websocket upgrade required"` and an `Upgrade: websocket` response header.
Pre-upgrade terminal setup (target preflight, editor probe, completion, and
tool and sandbox creation) runs under a 10s context budget. Subprocess
completion and editor probes use `WaitDelay` so inherited-pipe cleanup stays
bounded within that budget. Synchronous filesystem operations follow OS
scheduling rather than a strict wall-clock deadline. The browser WebSocket
connect timeout is 12s, slightly longer than that server setup budget.

```
GET /api/challenges/{id}/terminal
Upgrade: websocket
```

The shell uses a server-controlled per-session training kubeconfig scoped to
the intended kind cluster with no exec credential plugins. Its `kubectl` wrapper
rejects arguments that override that kubeconfig or target — including
`--kuberc`, `--proxy-url`, and `--as-user-extra`, normalized underscore and
shorthand variants, grouped protected shorthands, and config-mutating
commands — and fails closed on unrecognized options before the command and
during completion handling. Flag scanning stops at `--`, preserving remote
command arguments after it (for example `kubectl exec pod/web -- ls -s /tmp`),
and value-taking shorthand flags are accounted for by subcommand so
unambiguous forms such as `kubectl apply -fservice.yaml` and
`kubectl apply -f service.yaml` are accepted. Ambiguous flag-boundary cases
fail closed, including unknown value-taking options followed by `--` or a
dash-prefixed token, and shorthand options whose value-taking behavior cannot
be resolved before the command is known. Kubectl dispatches from the challenge
runner and terminal wrapper/completion run with kuberc preferences disabled
(`KUBERC=off`, `KUBECTL_KUBERC=false`). The restricted shell and editor
wrappers are learning guardrails, not OS-level isolation.

**Limits and lifecycle**

- At most five terminal sessions run concurrently; additional requests receive
  `503`.
- Client messages are limited to 64 KiB. Resize requests clamp to 500 columns by
  250 rows.
- Input delivery is bounded; if the input queue fills, the server terminates the
  session with cleanup instead of silently dropping input.
- The server bounds writes with deadlines and uses periodic ping/pong
  heartbeats with read deadlines to detect unresponsive peers.
- On normal shell exit or PTY read end, the server uses one aggregate 2s drain
  budget across PTY completion and WebSocket writer draining. It sends a normal
  WebSocket close (code `1000`) only when draining completes within that
  budget; otherwise bounded cleanup proceeds without the normal close frame.
  Cleanup closes the connection, terminates the shell, closes the PTY, removes
  the temporary sandbox, tool directory, and training kubeconfig, and releases
  the session slot. Read deadlines remain reader-owned and are not used to
  bound draining.
- Abnormal teardown paths (peer close or unresponsive peer, input queue
  overflow) keep bounded cleanup and close the connection and session
  resources.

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
    "message": "kubernetes API is not reachable"
  }
}
```

`status.message` is a stable client-facing summary. Server logs record the
request ID, cluster name, reachability, and safe error classification metadata
for failed operations; raw command output and credentials are not returned or
logged.

---

### Create kind Cluster

Creates a kind cluster named by `$CKTRAIN_KIND_CLUSTER`.
If unset, the default is `<repo-directory>-kind` (falling back to
`ck-train-kind` when the current directory cannot be determined).
Use a cluster name matching `[A-Za-z0-9._-]+`; Make and Tilt validate that
pattern before invoking kind.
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
{ "ok": false, "error": "<stable client-facing message>", "requestId": "<id>" }
```

The `X-Request-ID` response header and the body's `requestId` identify the same
server-generated correlation ID. Client errors use stable sanitized messages;
server logs record the request ID, operation, error type/category, and safe
classification metadata for command failures (such as binary, operation, exit
code, and stderr/stdout presence flags). Raw stderr/stdout and arbitrary error
text are deliberately not logged to avoid leaking secrets. HTML error responses
use a generic error status and do not expose internal details.

The HTTP status code reflects the error category:

| Status | Meaning |
|--------|---------|
| `400` | Bad request / invalid input |
| `403` | Forbidden — trusted same-origin request required |
| `404` | Resource not found |
| `405` | Method not allowed for this endpoint |
| `426` | Upgrade Required — a valid WebSocket upgrade is required (`Upgrade: websocket` response header) |
| `500` | Internal server error |
| `502` | Bad Gateway — kind target validation or downstream tool (kubectl / kind) failed |
