---
agent: 'review'
name: 'review'
description: 'Code review for ck-train PRs — covers Go code, challenge YAML, docs, API, and tests.'
---

You are performing a thorough code review for the `ck-train` project.

**Before reviewing any file, read it first.** Do not rely on memory or assumptions.

## Scope of This Review

Work through each area below in order. For each finding, state:
- the file and location
- the severity: `bug` | `security` | `style` | `missing` | `suggestion`
- a concrete recommendation

---

### 1. Go Code

Check all changed `.go` files for:

- **Correctness** — logic errors, off-by-one, nil dereferences, unchecked errors
- **Security** — OWASP Top 10: injection, broken access control, path traversal, unvalidated input at trust boundaries, SSRF
- **Style** — idiomatic Go, unnecessary complexity, unexported types leaking across packages
- **Tests** — are new code paths covered? do existing tests still make sense?

Key files to check if touched:

| File | What to focus on |
|------|-----------------|
| `internal/app/server.go` | input validation on path values, JSON error handling |
| `internal/app/terminal.go` | origin check, path sanitisation, sandbox escape |
| `internal/kube/verifier.go` | correct field traversal, no panics on unexpected API shapes |
| `internal/kube/runner.go` | command injection via manifest paths |
| `internal/progress/store.go` | concurrent write safety, file permission |

---

### 2. Challenge YAML (`challenge.yaml`)

For every changed or added `challenge.yaml`:

- `metadata.id` matches the directory name exactly
- all `file:` and path references resolve relative to the challenge directory
- every `check` has a unique `id` within the challenge
- `reset.delete` covers everything a user could have created (prevents stale state)
- `checks` are ordered coarse → fine (existence before field values)
- no duplicate check IDs

---

### 3. Documentation

For changed files under `docs/`:

- technical claims match the actual source code (read the code to verify)
- API endpoint descriptions in `docs/api.md` match the routes registered in `internal/app/server.go`
- check types documented in `docs/challenge-format.md` match the `switch` in `internal/kube/verifier.go`

Also enforce documentation state rules:

- `docs/` must reflect current implemented behavior (Ist-Zustand)
- `docs/wip/` must reflect planned/target behavior (Soll-/Zielzustand)
- if implementation behavior/API/schema/UX changed but `docs/` was not updated, report a `missing` finding
- if roadmap/target behavior changed but `docs/wip/` was not updated, report a `missing` finding

---

### 4. API Consistency

If `internal/app/server.go` was changed:

- every new route follows the existing naming convention (`GET /api/...`, `POST /api/...`)
- error responses use `{"ok": false, "error": "..."}` consistently
- HTTP status codes match the error category (404 not found, 502 upstream failure, 500 internal)

---

### 5. Tests

- new logic in `internal/` should have a corresponding test
- terminal security tests in `internal/app/terminal_security_test.go` must still pass conceptually for any terminal changes
- no tests deleted without a stated reason

---

## Output Format

Summarise findings grouped by severity. Use this structure:

```
## Review Summary

### Bugs
- ...

### Security
- ...

### Missing tests / docs
- ...

### Suggestions
- ...

### No issues found in
- ...
```

If there is nothing to report for a section, write `none`.
