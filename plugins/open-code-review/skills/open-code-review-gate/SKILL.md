---
name: open-code-review-gate
description: >
  Gate a delivery on a recorded review of the exact commit SHAs being
  delivered: `ocr review` writes an ocr.review-receipt/v1 attestation for a
  commit or range review, and `ocr gate` validates that receipt against the
  candidate before a push or hand-off. Use when receipt-driven development
  (RDD) is off and the repository still requires a review gate that fails
  closed. It decides whether a delivery may proceed; it does not review code
  itself.
license: Apache-2.0
compatibility: >
  Requires the `ocr` CLI installed (via `npm install -g
  @alibaba-group/open-code-review` or GitHub release binary). Producing a
  receipt needs a configured supported LLM provider; the gate itself never
  calls a model. The gate reads the local signing key at `$OCR_HOME/gate.key`.
metadata:
  author: alibaba
  homepage: https://github.com/alibaba/open-code-review
  version: "1.0.0"
---

# Open Code Review Gate

`ocr gate` answers one question: may this exact candidate be delivered? It answers from a receipt that binds a completed review to the resolved commit SHAs of that candidate.

## When this skill applies

Use it when RDD is off and the user wants, or the repository requires, a recorded review before delivery. When RDD is enabled, its publication gate wins; do not put this gate in front of it.

## What can be gated

Only a review whose endpoints are frozen to resolved SHAs can produce a receipt:

- a commit review: `ocr review --commit <sha> ...`
- a range review: `ocr review --from <base> --to <head> ...`

A workspace review reads a live working tree, so it writes no receipt and its JSON reports `replayable: false`. There is nothing for the gate to accept in that case.

## Step 1: Review the candidate and write its receipt

Review the candidate you intend to deliver, not a branch tip that may move, and let the review write the receipt:

```bash
ocr review --audience agent --from <base> --to <head> --format json \
  --background "business context" --receipt /tmp/review.receipt.json
```

```bash
ocr review --audience agent --commit <sha> --format json \
  --background "business context" --receipt /tmp/review.receipt.json
```

The receipt records repository identity, resolved base and head SHAs, the exact range, the source artifact digest, the rule-set hash, the prompt/input hash, provider and model, the verdict, a digest of the findings, and the timestamp.

A receipt can exist for a run that did not complete, and its `verdict` says what the run reached (`complete`, `partial`, `failed`, or `skipped`). That is why the gate checks the verdict and never reads file presence as a pass.

`ocr review` keeps its own exit codes, 0 and 1 only. Its exit code is not a gate result: read `review_status` and the findings as the `open-code-review` skill describes, and let `ocr gate` decide the delivery.

## Step 2: Gate the candidate

The command surface is frozen: these are the only options, there are no subcommands, and you must not invent additional flags, severity names, or exit codes.

```bash
ocr gate --receipt <path> [--repo <dir>] [--to <ref>] [--fail-on critical|high|medium|low] [--allow-unverified] [--format json|text]
```

- `--repo <dir>` selects the repository, defaulting to the current directory, and `--to` is resolved inside that repository.
- `--to` defaults to `HEAD`. A branch or tag name is fine: it is resolved to a SHA first.
- The receipt's head must equal that resolved SHA, and the receipt's base must be an ancestor of it.
- The gate recomputes the range fingerprint locally instead of trusting the receipt, and it checks the receipt's freshness.
- The receipt's verdict must be `complete`. A receipt's presence is never a pass; only a `complete` verdict counts.
- `--fail-on` defaults to `high`. Severity order is `critical` > `high` > `medium` > `low`, so the default fails on critical and high findings. A finding with no severity, or with one outside that vocabulary, counts as `high`.
- `--format` selects `text` or `json` and defaults to `text`. Prefer `text` when you will read the report and `json` when you will parse it; the exit code is the authoritative result either way.

## Exit codes

The gate owns these codes and fails closed. Nothing else is a gate outcome.

| Code | Meaning | What you must do |
|------|---------|------------------|
| `0` | The receipt validates against this candidate and no finding reaches the threshold. | Proceed with the delivery the user asked for, and report the reviewed base and head SHAs, the verdict, and the threshold used. |
| `10` | A finding at or above the `--fail-on` threshold. | Do not deliver. Read the findings, fix the ones at or above the threshold, and review again: the fix changes the candidate, so the old receipt no longer describes what would be delivered. `--allow-unverified` never clears this code. If the user decides to deliver anyway, report that as their decision, not as a passing gate. |
| `11` | No usable receipt: nothing at `--receipt`, or a receipt whose verdict is not `complete`. | Do not deliver. Produce a receipt for the exact candidate with Step 1 and gate again. Do not point the gate at an older receipt, a receipt from another branch, or a hand-edited file to get past it. |
| `12` | The receipt does not bind to this candidate: the head does not equal the resolved `--to`, the base is not an ancestor of it, the range fingerprint does not recompute, the receipt is stale, or its HMAC does not verify. | Do not deliver. This is the case the gate exists for. Re-review the candidate you actually intend to deliver and gate the new receipt. Diagnosing the mismatch is useful; editing, re-signing, or transplanting the receipt is not. |
| `13` | Environment or configuration error: the gate could not run its checks. | Do not deliver, and do not report this as a review result. Fix the cause and re-run. A configuration error is not evidence about the code under review. |

## `--allow-unverified`

`--allow-unverified` converts only `11` and `12` into `0`, and prints a warning on stderr. `10` stays `10`; nothing bypasses it.

It does not make a delivery verified. It records that the delivery went ahead without a validated receipt, so:

- use it only when the user has explicitly decided to deliver unverified;
- never add it to make a command pass, or in place of producing the receipt;
- always quote the warning and say the delivery was unverified in your report.

## What the receipt attests, and what it does not

The receipt is signed with HMAC-SHA256 using a local key at `$OCR_HOME/gate.key`, created with mode 0600; an existing key is tightened to 0600, and an entry that is not a regular file owned by the current user, including a symlink, is refused. Anyone holding that key can produce a receipt, so this is an attestation, not a tamper-proof authority.

What it does establish:

- a review ran against that repository at those resolved SHAs, with that rule set, prompt input, provider, and model;
- the run reached the recorded verdict, and the findings digest was signed together with it, so neither can be altered without the key;
- the receipt you are holding still validates against the candidate in front of you.

What it does not establish:

- that the review was good, that it considered everything, or that any finding was right;
- adversarial refutation: no refuter argues the review is wrong, and no causality is adjudicated;
- an independent validation pass: the gate validates the attestation, not the review's conclusions.

So never describe a gate pass as independent verification, as a second opinion, or as parity with RDD's review criteria.

## Reporting a gate result

Report the exit code, the receipt path, the resolved base and head SHAs, the threshold, and every finding at or above it. Keep a `0` reached through `--allow-unverified` distinct from a validated `0`. If the gate did not run at all, say that plainly instead of implying the candidate passed.

## Troubleshooting

**`ocr gate` is an unknown command**

The installed CLI predates this verb. Offer to upgrade with `npm i -g @alibaba-group/open-code-review@latest` and wait for approval, then rerun the same command once. If the verb is still missing, report that the gate is unavailable; do not substitute a bare review and call the delivery gated.

**Exit `13` naming the gate key**

`$OCR_HOME/gate.key` must be a regular file owned by the current user, with mode 0600. OCR creates it atomically and tightens an existing one. Do not delete, replace, or move the key, and do not redirect `OCR_HOME` to get past the error: a different key invalidates every receipt already written with the old one. Ask the user how to repair the path, and report the exact message.

**Exit `12` after an amend, rebase, or squash**

The candidate changed after the review, so the receipt no longer describes it. That is the expected behavior, not a bug: review the new candidate and gate its own receipt.

**No LLM configured**

Only Step 1 needs a provider. `ocr gate` is a local check and never calls a model. Configure the provider with `ocr config provider`, or use the `open-code-review-delegate` skill to produce the review when no separate OCR credentials exist.

## References

- Review invocation, findings verification, and provider setup: `skills/open-code-review/SKILL.md`
- Receipt schema and gate key handling: `internal/session/receipt.go`
- Repository: https://github.com/alibaba/open-code-review
