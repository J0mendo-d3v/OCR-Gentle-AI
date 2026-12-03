# ocr-gentle-gate - open-code-review as the RDD replacement in Gentle Shell

This fork makes `ocr` usable as Gentle Shell's review path while RDD is off, without modifying gentle-shell or gentle-pi.
Guarantee being restored: what gets delivered is exactly what was reviewed, and that fact is recorded. Not review-criterion parity.
Authority: S1-S9. Route: T1-T4 (T5 deferred). Evidence per task goes in the commit line.

## Specs

S1 - The harness is not modified. Every change lives in this fork. Trace: "la idea no es modificar gentle-shell" (L1).

S2 - Goal: OCR works as a natural alternative to RDD by restoring the guarantee "what is delivered is exactly what was reviewed, and it is recorded". This is an attestation guarantee, not parity of review criteria (no refuter, no validator, no adjudicated causality). Trace: "es incorporar este proyecto para que funcione de manera natural como una alternativa a RDD" (L1).

S3 - An advisory review never produces an authoritative artifact. Only `--from/--to` and `--commit` (endpoints frozen to resolved SHAs) may produce a receipt. `workspace` mode emits `replayable: false`, and `gate` rejects it with its own exit code.

S4 - Receipt schema `ocr.review-receipt/v1` carries: repository identity, resolved base and head SHAs, `exact_range`, `source_artifact_sha256` taken from the existing run manifest (`ocr.run-manifest/v1`), rule-set hash, prompt/input hash, provider and model, verdict, the findings themselves (published fields only, no model-internal thinking) together with their digest, and timestamp. Integrity: HMAC-SHA256 with a local key at `$OCR_HOME/gate.key`, created atomically with mode 0600; an existing key is tightened to 0600; any entry that is not a regular file owned by the current user, including a symlink, is refused. Receipt files are written atomically and never over the key path. The receipt is an attestation, not a tamper-proof authority: a holder of the local key can forge it.

S5 - The base review JSON always emits `schema_version` (`ocr.review/v1`). The change is additive: no existing field changes name, type, or meaning.

S6 - `review` keeps exit codes 0 and 1. The shipped skills keep working without modification; the ACP adapter and the bundled plugin adapters are out of this fork's scope (removed; upstream owns other-harness support). When `--receipt` is given, the receipt is written and verified before any output is emitted, so a failed receipt write never leaves stdout claiming a review that has no attestation.

S7 - New verb `ocr gate`: validates a receipt against the candidate being delivered (signed SHA match, base ancestry, freshness, and a `complete` verdict - file presence is never a pass), applies a severity threshold via `--fail-on critical|high|medium|low` (ordered critical > high > medium > low, default `high`), owns its own exit codes, and fails closed. `source_artifact_sha256` travels as attested metadata: it is reported, never recomputed, because it hashes the post-selection diff set and depends on effective `max_tokens` and file filters the receipt does not record. The HMAC is what proves the tool produced the receipt; no gate can prove the reviewer looked at everything. Frozen surface: `ocr gate --receipt <path> [--repo <dir>] [--to <ref>] [--max-age <duration>] [--fail-on critical|high|medium|low] [--allow-unverified] [--format json|text]`, where `--repo` defaults to the current directory like every other repository command and `--to` defaults to HEAD, the receipt's head must equal the resolved `--to`, and its base must be an ancestor of that head. Freshness means the receipt timestamp is neither in the future nor older than `--max-age`, which defaults to 168h and is disabled with `0`. Frozen exit codes: 0 pass, 10 a finding at or above the threshold, 11 no usable approval (no receipt, or a receipt whose verdict is not `complete`), 12 the receipt does not bind to this candidate (SHA or range mismatch, or an HMAC that fails), 13 environment or configuration error. `--format` defaults to `text`. `--allow-unverified` converts only 11 and 12 into 0, printing a warning on stderr; 10 is never bypassable. A finding with no severity, or one outside the documented vocabulary, counts as `high`.

S8 - `ocr hook install|uninstall --gate pre-push` is repository-scoped and refuses to overwrite a foreign hook without `--force`. Documentation states gate precedence when RDD is enabled: the RDD publication gate wins and the OCR hook must not be installed.

S9 - Gentle surface: `skills/open-code-review-gate/SKILL.md` plus one line in `AGENTS.md`. The fork ships no host-plugin manifests, so no plugin-tree copy exists; the antigravity installer and the plugin-contract workflow are upstream concerns and are removed here. Nothing in the harness prompt is touched.

## Tasks

T1 - S3, S4, S5 - Receipt core, frozen-candidate block, `schema_version` - writer - commit: 393f6b6
T2 - S6, S7 - `ocr gate` verb with its own exit codes - writer - commit: caa6add

T2 owns an additive `ocr.review-receipt/v1` extension: the findings travel inside the signed payload, so `--fail-on` has an authenticated severity to read.
T1b - S4 - Install the gate key without clobbering a concurrent creator (`os.Link`, no last-writer-wins rename) - writer - commit: a1cb718
T3 - S8 - Hook install/uninstall with precedence docs - writer - commit: 0db627a

Risk note for S8: the hook gates pushes against HEAD (the frozen install surface has no `--to`); per-ref binding is a future surface change. RDD precedence lives in the `ocr hook` help text.
T4 - S9 - Skill and AGENTS.md integration line - writer - commit: a37cc3a
T5 - deferred, not authorized - Stable finding identity and waivers, only if the gate needs them after real use
T6 - L14 - Remove non-Pi harness support (acp/, plugins/, host manifests, host docs) - writer - commit: pending

## Log

L1 - (user, verbatim) "este repositorio es un fork, por lo que vamos a a modificarlo para que sea compatible con gentle-shell, para esto primero vamos a ver la compatibilidad con gentle-shell, en que falla y que conflictos puede acarrear, la idea no es modificar gentle-shell, es incorporar este proyecto para que funcione de manera natural como una alternativa a RDD, analicemos"

L2 - (user, verbatim) "estamos en planeamiento"

L3 - (evidence) Gentle has no review-provider plugin API. The seam is the `gentle-ai` binary speaking `gentle-ai.review-integration/v2`; the harness pins a minimum native version and a capabilities identity, resolves the binary itself, and runs reviewer models through Pi's model registry. The pre-delivery gate is harness-internal, not a git hook. Implementing that contract in `ocr`, or impersonating the identity, was rejected.

L4 - (decision, user-selected) C - OCR as replacement with a mini-authority: RDD off, receipt bound to candidate SHAs, own gate verb, no harness modification.

L5 - (evidence, OCR side) Range and commit reviews already freeze endpoints to SHAs and seal the input; `ocr.run-manifest/v1` already carries `input.resolved_base/head/exact_range/source_artifact_sha256`. `review` exits 0 or 1 only. The base JSON has no `schema_version`. Findings carry no identity anchor. Workspace mode leaves the tree live.

L6 - (decision, approved) Plan adjusted to four additive slices. Exit codes belong to the new `gate` verb only, never to `review`, so existing consumers keep their contract. Finding identity and waivers are deferred.

L7 - (user, verbatim) "continuemos" - approves the adjusted plan: feature document, then T1.

L8 - (evidence) `model.LlmComment.Severity` is an optional free-form string documented as critical, high, medium, low (`internal/model/review.go:16-20`), so S7 now uses that vocabulary instead of the invented blocker/major pair. Telemetry defaults to disabled (`internal/telemetry/config.go:32`), so no new opt-out is added and the data-boundary concern from planning is closed.

L9 - (evidence, independent verifier) T1 blocker: a symlinked `gate.key` pointing at a 32-byte attacker-known file was accepted as the signing key, making every later receipt forgeable by whoever seeded it. S4 now requires a regular-file check, atomic creation, permission tightening, and an atomic receipt write. Adjudicated and accepted as-is: an empty `repository.identity_sha256` for repos without a usable origin (T2's gate recomputes identity); a receipt may exist for a failed run, so T2's gate must require a `complete` verdict and never read file presence as a pass. Verified clean: constant-time compare, full 13-field MAC coverage, no silent degradation on a missing key, and no receipt possible for a workspace review.

L10 - (evidence) Adding a skill needs only a valid `SKILL.md` (frontmatter `name` equal to the directory, non-empty `description`), an identical copy under `plugins/open-code-review/skills/` because that is the only tree plugin manifests resolve, LF endings, and in-repo-resolvable links. Skills are absent from the npm tarball, and both the antigravity installer and the plugin-contract workflow enumerate directories dynamically, so no installer edit is required. A docs page and a README row are optional and would drag in `pages/` slug, sidebar, and i18n key changes, so they stay out of scope. Pre-existing drift between `skills/open-code-review/SKILL.md` and its plugin copy was observed and is not fixed here.

L11 - (decision) Freshness is frozen as "timestamp not in the future and not older than `--max-age`, default 168h, `0` disables", so the gate cannot be satisfied by an ancient receipt and the skill has a concrete rule to state. T1 landed as one commit of 2083 total authored lines across three slices; that is past the review-size target, so the delivery shape (one branch, chained PRs, or a single PR) is chosen when publishing, and the boundary is recorded here rather than silently exceeded.

L12 - (decision) Two spec gaps surfaced while building T2 and both were fixed in the spec rather than worked around. (a) Local recomputation of `source_artifact_sha256` is impossible from git alone because it hashes the post-selection diff set, so S7 now treats it as reported metadata; the HMAC already proves the tool produced the verdict for those SHAs, and no gate can prove a reviewer read everything. (b) The receipt carried only a findings digest, so `--fail-on` had no authenticated severity: findings now travel inside the signed payload, keeping one invariant, that the whole receipt document is signed.



L13 - (evidence, native review of 393f6b6) The provider's reviewer corroborated two candidate-caused CRITICAL findings and demanded one bounded correction. R3-001: the receipt is written only after output emission, so a failed receipt write leaves stdout claiming a review that has no attestation - S6 now requires the receipt to be written and verified before any output. R3-002: the new permission tests assert 0600 via FileMode.Perm, which fails on Windows where Go reports writable files as 0666 - S4 tests must be platform-safe. The whole-branch review had already been refused with lens_context_budget_exceeded, so this review runs as a per-commit chain: the skill commit approved earlier (one informational duplicate-skill advisory), and the feature-doc commit was skipped by the provider as a passive delta over an acknowledged predecessor.

L14 - (user, verbatim) "ahora si bien es cierto nuestro repositorio tiene compatibilidad para otros harneses, pero nuestra finalidad no es dar soporte a otros, solo a Pi-agent y por consecuencia a Gentle-Shell, entonces esto debemos sacarlo porque no tiene sentido, el repositorio original se encarga de eso" - (decision) removal scope: `acp/`, `plugins/`, `.claude-plugin/`, `.agents/`, `.kimi-plugin/`, `.antigravity-plugin/`, `.claude/commands/`, `CLAUDE.md`, their CI workflows (`acp-ci.yml`, `plugin-contract.yml`, `pr-helper.yml` filters, `check-plugin-contract.js`), and their README/CONTRIBUTING/ROADMAP/pages surfaces. Kept: `extensions/` (IDE viewers, not agent harnesses), the `opencodereview/` wrapper, the delegate engine and root `skills/`. `.atl/` provenance unknown, kept pending user decision.
L15 - (evidence, completion) T6 executed as a 19-commit chain on feat/ocr-gentle-gate-slices (7 for acp/, 3 for plugins/, manifests+CI, consumers repair, docs claims, 3 pages registry slices, tr.test narrowing, final page trims) after the single 30k-line unit 04286ff exceeded the native lens-context budget. Every commit got its own native review (approved, authority burned; ~1 reviewer run each). Final tree equals the removal unit's tree modulo the docs-coherence rewrites, which are strictly more complete. Verified at the tip: go build clean, package suites green (one git safe.directory locale flake resolved), pages suites at the pre-existing 62-failure localStorage baseline. RDD was turned off for this clone (review mode disable --scope clone), cancelling the pre-push gate; delivery shape (push/PR form) remains an open user decision. Preserved backups: feat/ocr-gentle-gate (unit version), backup/removal-unsliced.
