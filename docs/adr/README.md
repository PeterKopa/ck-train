# Architecture Decision Records

An Architecture Decision Record (ADR) explains why CK-Train chose a particular design and which trade-offs came with it.

## Decisions

- [0001 — Define challenges as YAML packages](0001-yaml-challenge-packages.md) (Accepted)
- [0002 — Share GoDog scenarios across the CLI and browser](0002-godog-playability.md) (Accepted)
- [0003 — Keep translations alongside shared challenge definitions](0003-localized-challenge-text.md) (Accepted)
- [0004 — Derive canonical English challenge text from locale maps](0004-canonical-localized-challenge-text.md) (Accepted)

## When to write an ADR

During planning, ask whether the change makes a lasting choice about module responsibilities, a shared contract or a technology that would be costly to replace. Record the decision once the team has settled it.

Changing how challenge packages express verification rules can warrant an ADR. Adding a challenge that uses existing rules is routine content work. Bug fixes within the current design, agent settings, model selection and team workflows fall outside this scope.

Keep open proposals in GitHub issues. Use the [architecture overview](../architecture.md) for the current design.

## How to record a decision

1. Copy the [template](template.md) to the next unused four-digit number and a short name, such as `0002-short-name.md`. Add it to the index above in the same change.
2. Use **Accepted** for an adopted decision. For an existing design, label the record retrospective and distinguish the recording date from the original decision date.
3. Preserve the reasoning. When a new decision replaces an old one, mark the old record **Superseded** and link both records to each other. Use **Deprecated** when a decision is retired without a replacement.
