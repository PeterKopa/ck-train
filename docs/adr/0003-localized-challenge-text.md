# 0003 — Keep translations alongside shared challenge definitions

- Status — Accepted
- Decision date — 2026-12-27
- Recorded on — 2026-12-27

## Context

A learner working in German and a learner working in English should solve the same Kubernetes task. If a translation changes the expected image or replica count, the two learners face different grading rules. The [YAML package](0001-yaml-challenge-packages.md) already groups a task, its resources and its checks under a single ID.

## Decision and rationale

Keep one package and one challenge ID. Place optional locale maps beside the text they translate in `challenge.yaml`. For example, a check can carry German and English messages in `messageI18n` while its resource, type and expected value appear once. Keep each language's instructions as an ordered list so translators can split a sentence into two steps without changing another language's list.

Use locale keys such as `de` and `en` instead of fixed language fields. Keep language selection in the presentation layer. The runner and verifier use the same manifests, file paths and rules for all languages. Use English as the fallback when selecting translated content. Existing single-language packages retain their original text.

## Alternatives

- A package per language would allow independent editing but duplicate manifests and verification rules. The copies could drift.
- Separate translation catalogues would shorten large challenge files but require stable keys and cross-file checks for every hint and message.

## Consequences

Adding a language requires no new Go fields. A language change can preserve the learner's progress, cluster state and [GoDog solution path](0002-godog-playability.md). Translators must keep resource names and commands accurate in every language.

Inline translations make long files larger. The schema alone cannot guarantee translation completeness or choose a display language. The [format guide](../challenge-format.md#localized-challenge-text) describes what the loader and UI currently support.
