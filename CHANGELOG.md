# Changelog

Notable changes to this repository, newest first. Each PR adds a Changie
fragment under `.changes/unreleased/`; merging to `main` releases them.

## v0.3.0 - 2027-01-01

### Changed

* stripe-go 87.3.0, go-mail 0.8.2 and x/image 0.49.0; the module now needs Go 1.26.10

## v0.2.6 - 2026-12-28

### Fixed

* Dependency updates: fix(go): update module github.com/jackc/pgx/v5 to v5.14.1

## v0.2.5 - 2026-12-25

### Fixed

* Dependency updates: feat(go): update module github.com/stripe/stripe-go/v86 to v86.4.2

## v0.2.4 - 2026-12-25

### Fixed

* Dependency updates: feat(go): update module github.com/jackc/pgx/v5 to v5.14.0

## v0.2.3 - 2026-12-21

### Fixed

* Dependency updates: chore(container): update image golang to 8a75a68

## v0.2.2 - 2026-12-14

### Fixed

* Dependency updates: chore(container): update image golang to 116c17d

## v0.2.1 - 2026-12-09

### Fixed

* Dependency updates: chore(container): update image golang to cf2fc05

## v0.2.0 - 2026-11-28

### Changed

* The service is now things-api, in the repository iT3E/tnwks-things-api. The Go module path is github.com/iT3E/tnwks-things-api, the binary and entrypoint are /things-api, and the image is ghcr.io/it3e/tnwks-things-api. The defaults of POSTGRES_DB, POSTGRES_SERVER, PUBLIC_BASE_URL and SMTP_FROM use the new names, and the mail subjects and sign-off say "Things". A deployment that sets these values itself sees no change from the defaults.

## v0.1.2 - 2026-11-09

### Fixed

* Dependency updates: feat(go): update module github.com/jackc/pgx/v5 to v5.12.0

## v0.1.1 - 2026-11-09

### Fixed

* Dependency updates: feat(container): update image golang to v1.27

## v0.1.0 - 2026-11-03

### Changed

* CI and the repo setup now come from iT3E/app-template v0.1.0: the workflows are thin callers of its reusable workflows, and Copier manages the shared files (.copier-answers.yml). Same checks and image tags as before; Renovate gets template updates as their own PRs.
