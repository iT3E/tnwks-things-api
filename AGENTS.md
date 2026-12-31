# AGENTS.md

How to work in this repo. It follows the app-repo standard in
[iT3E/app-repo-template](https://github.com/iT3E/app-repo-template), which
manages most of the repo setup (`.copier-answers.yml` lists the release);
tnwks-ops is the reference for anything not covered there.

## What this is

The storefront's backend: a small Go service (stdlib `net/http`, `pgx/v5`,
Postgres, Stripe, SMTP). CI builds the image `ghcr.io/it3e/<this repo>`,
which is public. tnwks-ops deploys `:main` from
`kubernetes/apps/production/things-api/`; the manifests, secrets and
database live there, not here.

## Change workflow

- Every change goes through a PR, squash-merged. Never push to `main`.
  No ruleset enforces this yet, so it is up to you: merge with `gh-merge-safe.sh <pr> iT3E/<this repo>`, which
  refuses unless every check passed. Renovate merges its own PRs only when
  every check is green (`ignoreTests: false`).
- Install the hooks once per clone: `task precommit:init`.
- Add a Changie fragment (`changie new`, under `.changes/unreleased/`) or
  label the PR `skip-changelog` (docs, CI-only, chores). Merging fragments
  cuts a release: `release.yaml` tags `vX.Y.Z` and builds `:X.Y.Z`. Kinds:
  Fixed/Security are a patch, Added/Changed/Deprecated/Removed a minor,
  Breaking a major.
- Renovate PRs carry no fragment. A merged one that changed what goes into
  the image (dependencies, the Dockerfile) releases a patch by itself
  (`auto-fragment`, "Dependency updates"); template and CI-only updates
  release nothing. A PR by a person always brings its own fragment.
- Image tags: `:main` and `:sha-<short>` on every merge, `:<version>` and
  `:sha-<short>` on a release tag. tnwks-ops pins `:<version>@sha256` and
  its Renovate moves the pin on each release, so don't rename or drop tags
  without changing tnwks-ops first.
- Checks: `build.yaml` (gofmt, go vet, golangci-lint on new issues, `go test
  -race`, the Docker build), `privacy`, `betterleaks`, `changelog`,
  `actionlint` (workflow changes only), and the labeler. Locally: `task test`,
  `task lint`.
- The workflows are thin callers of the reusable workflows in
  iT3E/github-workflows, pinned by the template, and the files listed in
  app-repo-template's README are managed by Copier. Change them there; a
  template release reaches this repo as a
  `copier update` PR (Renovate, label `renovate/template`, merged by
  Renovate when green, or `task template:update`). A local edit to a managed file survives
  updates, but keep those rare.

## Privacy

The image is public, and the same rules as tnwks-ops apply here: no family
names (first names, nicknames, surname), personal email addresses, schools,
ages, addresses or anything else that says who is who. That covers files,
paths, commit messages, your git identity, PR and issue titles and bodies,
comments and reviews.

- `bin/privacy-check` checks the tnwks-ops denylist. CI reads it from the
  `PRIVACY_TERMS` secret (`task privacy:sync` refreshes it); locally it
  reads `$PRIVACY_TERMS` or a tnwks-ops checkout at `../tnwks-ops`.
- Before posting a PR body, comment or review, write it to a file, run
  `bin/privacy-check --text < file`, and post with `--body-file`.
- The storefront is public under its own name (the owner's call), and that
  name is on the denylist. `.github/privacy-allow` lists the files that
  carry it; every other file, and any new one, is checked in full. Commit
  messages, PR text and comments have no exceptions: call it "the
  storefront" there.
- Other exceptions (`.github/privacy-allow`, `privacy:allow` on a line) are
  the owner's call. Don't add one to get a PR through.
- Never put a credential in a file or doc. Secrets are SOPS Secrets in
  tnwks-ops and reach the service as env vars.

## Writing

Plain prose, short sentences. No emdashes in new prose (use a comma, colon
or parentheses). No AI attribution (a tool's co-author trailer, a "generated
with" line or a tool's link) in commits, PR titles or bodies, or comments:
`bin/privacy-check` fails them.
