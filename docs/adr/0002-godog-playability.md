# 0002 — Share GoDog scenarios across the CLI and browser

- Status — Accepted
- Decision date — Unknown (retrospective)
- Recorded on — 2026-12-27

## Context

A [challenge package](0001-yaml-challenge-packages.md) describes the desired cluster state. A learner also needs a way to reach it. A command that succeeds directly through `kubectl` can still fail when entered through the browser terminal. To diagnose that difference, we need to try the same solution through both channels.

## Decision and rationale

Write each solution path once as a Gherkin Scenario Outline tagged `@paired-playability`. GoDog connects the readable steps to shared Go code. The two Examples rows select the channel. The CLI runs `kubectl` directly and the GUI types the same commands into the browser terminal.

Each example starts independently, records which checks already pass, runs the ordered commands and waits for the application verifier to confirm success. In [basic-workload](../../internal/e2e/features/playability/basic-workload.feature), only the namespace check passes at the start. After the learner creates the Deployment and Service, all nine checks must pass in each channel.

Keeping the commands and expected results together makes the solution easy to review. A change to the command sequence applies to both channels.

## Alternatives

- Separate CLI and browser scripts allow channel-specific solutions, but the scripts can drift and make failures harder to compare.
- A table-driven Go test can share commands across channels. Gherkin lets challenge authors read and extend a solution using existing steps without editing the Go test harness.

## Consequences

Every new challenge scenario must ship with a paired GoDog E2E test in the same change. The [coverage test](../../internal/e2e/suite_test.go) checks that each challenge ID has a paired scenario. Reviewers check that each additional solution path has its own outline.

Running both examples takes more time and requires a Kubernetes cluster and a browser. The cluster-free checks catch missing coverage and malformed pairs early. The [live suite](../development.md#e2e-playability-suite) runs both examples against the cluster to prove the solution works.
