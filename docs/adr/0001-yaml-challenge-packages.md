# 0001 — Define challenges as YAML packages

- Status — Accepted
- Decision date — Unknown (retrospective)
- Recorded on — 2026-12-27

## Context

CK-Train needs a growing catalogue of Kubernetes exercises. Each exercise has its own instructions, starting resources and success criteria. Many exercises share operations such as checking a container image or a Service port.

## Decision and rationale

Keep each exercise in a directory with a `challenge.yaml` file. The file names the setup and reset resources, points to hints and a solution, and declares the checks. A shared [Go loader](../../internal/challenges/loader.go) reads the package and the [verifier](../../internal/kube/verifier.go) evaluates its checks.

This separates the expected cluster state from the code that inspects Kubernetes. Authors can use the same YAML syntax they already use for Kubernetes manifests. For example, [basic-workload](../../challenges/basic-workload/challenge.yaml) specifies the expected image and port without implementing Kubernetes API calls.

## Alternatives

These comparisons explain the current design retrospectively.

- A Go implementation per exercise would allow arbitrary logic but would require a code change and rebuild for every new exercise.
- A script per exercise could express custom checks but would leave each author responsible for consistent error reporting and results.

## Consequences

Authors can add exercises using existing checks without changing the Go application. A fix to a shared check benefits every exercise that uses it.

The [challenge format](../challenge-format.md) is a contract between content and code. Authors must stay within its supported checks. A new kind of check requires Go implementation and tests. Changes to the contract must account for existing packages.
