# 0004 — Derive canonical English challenge text from locale maps

- Status — Accepted
- Decision date — 2026-12-28
- Recorded on — 2026-12-28

## Context

[ADR 0003](0003-localized-challenge-text.md) keeps translations beside the shared challenge definitions and selects the display language in the presentation layer. It also kept the single-language fields as the canonical text, so multilingual packages carried text that repeated an entry already present in a locale map. Hint bodies added a second path through Markdown files.

A package can express the same task in each required language without carrying the text twice. The loader and the presentation layer need one clear rule for which value wins when both forms exist.

## Decision and rationale

Treat the `en` entry of each translation map as the canonical source of the text. A multilingual package declares its text in the locale maps only. After validating every required locale, the loader derives the in-memory legacy values from `en`: the challenge title, summary, a copy of the instructions list, each hint title, each hint body and each check message. When a legacy field and its map both exist, the map wins. The verifier uses the derived English check message.

A complete `hints[].textI18n` makes the hint Markdown file optional. A supplied `file` keeps path validation, and single-language packages still use readable hint files.

Select each display field per field: the chosen locale, then `en`, then the original value. This refines the earlier order that placed the configured default before English. Request negotiation still chooses the request locale, and the field fallback stays within that negotiated language and English.

Keep the canonical base check message in new progress records: the English entry for multilingual packages and the original message for single-language packages. The server persists the raw verification result before localizing the API response, and pages localize saved results by check ID when they render. Existing progress files need no migration.

## Alternatives

- Keep the legacy fields as canonical text and treat maps as overrides. This preserves old files unchanged but continues to duplicate every sentence in multilingual packages and leaves two sources that can drift.
- Store only legacy text and derive all translations from it. This removes duplication but prevents authors from providing localized text at all.
- Store a localized message in each progress record. The raw record would then depend on the language of the verification request, while the canonical base message keeps raw records independent of the request language; rendering by check ID remains available.

## Consequences

Shipped challenges carry each sentence once per language, with inline hints and no hint Markdown files. Multilingual authors can omit the legacy fields; single-language packages keep loading unchanged, with their original text mapped into `en` at load time. Validation errors name the field and locale, such as `spec.checks[0].messageI18n.en`, so missing entries fail before derivation.

The `en` key is a compatibility and fallback key, not a claim about the source language of single-language packages. Progress files written before this decision keep their stored messages and are localized by check ID when rendered. The [format guide](../challenge-format.md#localized-challenge-text) and [language selection](../api.md#language-selection) describe the current contract.
