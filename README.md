# tnwks-things-api

The write-backend for the shop's storefront on the sites platform
(`sites.tnwks.us/things/`). A small Go + Postgres service, modelled on
the sibling [`tnwks-packing-api`](https://github.com/iT3E/tnwks-packing-api):
stdlib `net/http`, `pgx/v5`, raw parameterized SQL, idempotent
`CREATE TABLE IF NOT EXISTS` migrations on startup, a distroless image.

## Public vs admin — one service, two ingresses

Unlike packing-api, which has only an internal address, this service has both surfaces, split by
URL prefix. The split is enforced at the **cluster ingress**, not in the code:

- **Public** (no auth) — everything NOT under `/admin`: browse the catalog, view
  a product + its images, `POST /checkout`, the Stripe webhook, and read one
  order's status by its opaque token.
- **Admin** (behind oauth2-proxy) — everything under `/admin/*`: manage products,
  upload images, view orders, update shipping.

Two Ingress objects in `tnwks-ops` point at this one Service — a public one for
the bare paths and an oauth2-gated one for `/things/api/admin/*`. By the
time an admin request lands here it's already authenticated; the service reads
`X-Auth-Request-Email` only as a `updated_by` provenance stamp, never for
access control. The Stripe webhook is public (Stripe must reach it) and secured
by signature verification.

## Endpoints

Public:

| Method | Path | Notes |
|---|---|---|
| GET | `/healthz` | liveness |
| GET | `/products` | active + in-stock catalog |
| GET | `/products/{id}` | one product (404 if inactive) |
| GET | `/products/{id}/image/{imageId}[/thumb]` | image bytes, `ETag` + 1y immutable cache, `If-None-Match` → 304 |
| POST | `/checkout` | recompute price server-side, create pending order + Stripe Checkout session |
| POST | `/webhooks/stripe` | signature-verified, idempotent fulfillment |
| GET | `/order/{token}` | order status by opaque token — no email/address exposed |

Admin (under `/admin`, ingress-gated):

| Method | Path | Notes |
|---|---|---|
| GET/POST | `/admin/products` | list (incl. hidden) / create |
| PATCH/DELETE | `/admin/products/{id}` | edit / soft-delete |
| POST | `/admin/products/reorder` | `{ids:[…]}` |
| POST | `/admin/products/{id}/images` | multipart upload (re-encoded + thumbnailed) |
| DELETE | `/admin/products/{id}/images/{imageId}` | remove image |
| POST | `/admin/products/{id}/images/reorder` | `{ids:[…]}` |
| GET | `/admin/orders[?status=]` | order queue |
| GET | `/admin/orders/{id}` | one order |
| PATCH | `/admin/orders/{id}/shipping` | `{status?,carrier?,trackingNumber?}` — shipping→ fires buyer email |

## Correctness properties

- **Price integrity** — `/checkout` ignores any client price; the Stripe amount
  and order totals derive solely from the `products` rows at checkout time.
- **Webhook idempotency** — two guards: the `stripe_events` ledger (dedupe by
  event id) and a `WHERE status='pending'` conditional flip to paid.
- **Email dedupe** — a unique `(order_id, kind)` index on `email_outbox` means a
  webhook retry never double-sends.
- **Images in Postgres** — uploads are re-encoded to bounded JPEG (full ≤1600px,
  thumb ≤400px), stored as `BYTEA` with a sha256 ETag; served with a 1-year
  immutable cache. (No object store needed at this scale; MinIO is the migration
  path if the catalog ever grows.)
- **Order tokens** — 32 bytes of `crypto/rand`, URL-safe, unique; the capability
  that lets an anonymous buyer read their order.

## Environment

| Var | Default | Notes |
|---|---|---|
| `PORT` | `8080` | |
| `DATABASE_URL` | — | full DSN; else the discrete vars below |
| `POSTGRES_{USER,PASSWORD,SERVER,PORT,DB,SSLMODE}` | `app`/…/`things_api`/`prefer` | CNPG-reflected secret |
| `STRIPE_SECRET_KEY` | — | `sk_test_…` in dev; checkout is disabled (503) without it |
| `STRIPE_WEBHOOK_SECRET` | — | `whsec_…`; webhook is disabled (503) without it |
| `PUBLIC_BASE_URL` | `http://localhost:4200/things` | for Stripe success/cancel + email links |
| `SMTP_{HOST,PORT,USERNAME,PASSWORD}`, `SMTP_FROM` | — | reuses cluster mail creds; email no-ops if unset |

## Local development

```bash
# 1. Postgres
docker run -d --name rt-pg -e POSTGRES_PASSWORD=devpass -e POSTGRES_USER=app \
  -e POSTGRES_DB=things_api -p 55433:5432 postgres:16-alpine

# 2. Run (test-mode Stripe key optional; checkout/webhook 503 without it)
POSTGRES_USER=app POSTGRES_PASSWORD=devpass POSTGRES_SERVER=localhost \
  POSTGRES_PORT=55433 POSTGRES_DB=things_api POSTGRES_SSLMODE=disable \
  PUBLIC_BASE_URL=http://localhost:8080 go run .

# 3. Check
go vet ./... && go test ./...
curl localhost:8080/products
```

For live webhook testing use the Stripe CLI:
`stripe listen --forward-to localhost:8080/webhooks/stripe`.

## Deployment

Image `ghcr.io/it3e/tnwks-things-api:main`, built + pushed by
`.github/workflows/build.yaml` on merge to `main` (also `:sha-…`); a release
tag `vX.Y.Z` also pushes `:X.Y.Z`. Kubernetes manifests
(Deployment/Service + the two Ingresses + a CNPG `things_api` Database + the SOPS
Stripe secret) live in `tnwks-ops` under
`kubernetes/apps/production/things-api/`.

## Workflow

This repo follows the app-repo standard in tnwks-ops
(`docs/development/app-repos.md`); `AGENTS.md` has the short version.

- Changes go through PRs, never straight to `main`. Merge only when every
  check is green (`gh-merge-safe.sh <pr> iT3E/tnwks-things-api`).
- `task precommit:init` installs the hooks: betterleaks, the privacy
  denylist (staged files, git identity, commit message) and gofmt.
- Each PR adds a Changie fragment (`changie new`) or carries the
  `skip-changelog` label. Merging fragments cuts a release (`vX.Y.Z` tag,
  GitHub Release, image `:X.Y.Z`).
- Renovate keeps Go modules, the Dockerfile's base images (pinned by
  digest), Actions and hooks current. Patch, digest and non-0.x minor
  updates merge themselves once CI is green; majors wait for review on the
  Renovate Dashboard issue.
