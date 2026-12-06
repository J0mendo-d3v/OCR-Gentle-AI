# npm fork release pipeline

Fork must publish its own npm packages so `pnpm add -g` pulls OUR code (with gate/hook verbs), not upstream v1.14.7.

## Specs

- S1: Main package is `@j0mendo-d3v/ocr-gentle-ai` (lowercase, npm requirement). User quote: "@j0mendo-d3v/ocr-gentle-ai".
- S2: First release tag `v0.1.0`. User quote: "v0.1.0".
- S3: Publish authorization method: npm trusted publishing (OIDC), user quote: "Trusted publishing (recomendado)". No tokens in config or repo.
- S4: Binary download URLs (`ocrConfig.urlPattern` / `checksumPattern`) point to `https://github.com/J0mendo-d3v/OCR-Gentle-AI/releases/download/v{version}/...` so the launcher pulls fork releases.
- S5: Platform packages rename to `@j0mendo-d3v/ocr-<os>-<arch>` consistently in `package.json` optionalDependencies, `npm/<platform>/package.json`, and `scripts/platform.js`.
- S6: Launcher's missing-binary error message in `bin/ocr.js` instructs installing the fork package.
- S7: CI builds and releases on cloud-hosted runners (fork has no self-hosted runner): `build` and `release` jobs change `runs-on: self-hosted` -> `ubuntu-latest`; `npm-publish` and `verify-trusted-publishing` stay cloud-hosted.
- S8: No other hardcoded upstream identity (`@alibaba-group/...`) remains in the launcher/install path.
- S9: All install references in the three skills' SKILL.md point to `pnpm add -g @j0mendo-d3v/ocr-gentle-ai` (compatibility sections, troubleshooting install lines, and reference links); no install instruction or npm package reference in those skills may point at upstream.
- S10: Version placeholder stays `0.0.0` in source; CI injects the tag version at publish time (existing mechanism, unchanged).

## Tasks

- T1 (S1-S6, S8-S10): rename launcher surface: 7 package.json files, scripts/platform.js, bin/ocr.js, skills SKILL.md compat lines. DONE: commit 30301f1 (S9 broadened mid-task; follow-up included).
- T2 (S7): release.yml runner changes only. DONE: commit 5a8a324 (incl. stale-comment wording pass).
- T3 (S3, S7): human-side npm setup (after T1/T2): create org `j0mendo-d3v`, register Trusted Publisher for every package (repo `J0mendo-d3v/OCR-Gentle-AI`, workflow `release.yml`), then tag `v0.1.0`. NOT a code change; owner decision/step.

## Log

- L1 (verbatim user request): "ok vamos por lo recomendado" — following recommendation: publish fork npm package first, skills install second, OCR provider config later.
- L1 (verbatim decisions answered via ask_user_question): name "@j0mendo-d3v/ocr-gentle-ai"; credentials "Trusted publishing (recomendado)"; version scheme "v0.1.0".
