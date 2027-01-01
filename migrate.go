package main

import "context"

// migrate creates the schema on startup. Like packing-api, migrations are just
// idempotent CREATE TABLE IF NOT EXISTS DDL run every boot — no migration tool.
// All table/column names are constants (never user input), so this is safe.
//
// Design conventions carried over from packing-api:
//   - soft delete (`deleted BOOLEAN`) on catalog rows so ids never get reused and
//     an accidental delete is recoverable; orders are NOT soft-deleted (they are
//     financial records) and instead gain a `canceled` status;
//   - `position INTEGER` for user-defined ordering;
//   - `updated_by` / `updated_at` provenance on mutable rows.
func (s *server) migrate(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
		-- ---- products ----
		CREATE TABLE IF NOT EXISTS products (
			id            BIGSERIAL PRIMARY KEY,
			name          TEXT        NOT NULL,
			description   TEXT        NOT NULL DEFAULT '',
			price_cents   INTEGER     NOT NULL CHECK (price_cents >= 0),
			currency      TEXT        NOT NULL DEFAULT 'usd',
			made_to_order BOOLEAN     NOT NULL DEFAULT TRUE,
			qty_on_hand   INTEGER     NOT NULL DEFAULT 0 CHECK (qty_on_hand >= 0),
			active        BOOLEAN     NOT NULL DEFAULT FALSE,
			position      INTEGER     NOT NULL DEFAULT 0,
			updated_by    TEXT        NOT NULL DEFAULT '',
			updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
			created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
			deleted       BOOLEAN     NOT NULL DEFAULT FALSE
		);
		CREATE INDEX IF NOT EXISTS products_live_idx ON products (deleted, active, position);

		-- ---- product_images (BYTEA: optimized full-size + thumbnail) ----
		CREATE TABLE IF NOT EXISTS product_images (
			id                 BIGSERIAL PRIMARY KEY,
			product_id         BIGINT      NOT NULL REFERENCES products(id),
			content_type       TEXT        NOT NULL,
			bytes              BYTEA       NOT NULL,
			thumb_bytes        BYTEA       NOT NULL,
			thumb_content_type TEXT        NOT NULL DEFAULT 'image/jpeg',
			etag               TEXT        NOT NULL,
			byte_size          INTEGER     NOT NULL,
			position           INTEGER     NOT NULL DEFAULT 0,
			updated_by         TEXT        NOT NULL DEFAULT '',
			updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
			created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
			deleted            BOOLEAN     NOT NULL DEFAULT FALSE
		);
		CREATE INDEX IF NOT EXISTS product_images_live_idx
			ON product_images (product_id, deleted, position);

		-- ---- orders ----
		-- status: pending -> paid -> shipped -> delivered  (also: canceled)
		CREATE TABLE IF NOT EXISTS orders (
			id                    BIGSERIAL PRIMARY KEY,
			token                 TEXT        NOT NULL UNIQUE,
			status                TEXT        NOT NULL DEFAULT 'pending',
			buyer_name            TEXT        NOT NULL DEFAULT '',
			buyer_email           TEXT        NOT NULL DEFAULT '',
			ship_line1            TEXT        NOT NULL DEFAULT '',
			ship_line2            TEXT        NOT NULL DEFAULT '',
			ship_city             TEXT        NOT NULL DEFAULT '',
			ship_state            TEXT        NOT NULL DEFAULT '',
			ship_postal           TEXT        NOT NULL DEFAULT '',
			ship_country          TEXT        NOT NULL DEFAULT 'US',
			currency              TEXT        NOT NULL DEFAULT 'usd',
			subtotal_cents        INTEGER     NOT NULL DEFAULT 0,
			total_cents           INTEGER     NOT NULL DEFAULT 0,
			stripe_session_id     TEXT        NOT NULL DEFAULT '',
			stripe_payment_intent TEXT        NOT NULL DEFAULT '',
			carrier               TEXT        NOT NULL DEFAULT '',
			tracking_number       TEXT        NOT NULL DEFAULT '',
			shipped_at            TIMESTAMPTZ,
			delivered_at          TIMESTAMPTZ,
			paid_at               TIMESTAMPTZ,
			updated_by            TEXT        NOT NULL DEFAULT '',
			updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
			created_at            TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		CREATE INDEX IF NOT EXISTS orders_status_idx ON orders (status, created_at DESC);
		-- Idempotency guard #1: a Stripe session can bind at most one order.
		CREATE UNIQUE INDEX IF NOT EXISTS orders_session_idx
			ON orders (stripe_session_id) WHERE stripe_session_id <> '';

		-- ---- order_items (line snapshot; price/name frozen at purchase) ----
		CREATE TABLE IF NOT EXISTS order_items (
			id               BIGSERIAL PRIMARY KEY,
			order_id         BIGINT   NOT NULL REFERENCES orders(id),
			product_id       BIGINT   NOT NULL REFERENCES products(id),
			name_snapshot    TEXT     NOT NULL,
			unit_price_cents INTEGER  NOT NULL,
			quantity         INTEGER  NOT NULL CHECK (quantity > 0),
			line_total_cents INTEGER  NOT NULL
		);
		CREATE INDEX IF NOT EXISTS order_items_order_idx ON order_items (order_id);

		-- ---- stripe_events (webhook idempotency ledger — guard #2) ----
		CREATE TABLE IF NOT EXISTS stripe_events (
			event_id    TEXT        PRIMARY KEY,
			type        TEXT        NOT NULL,
			received_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		-- ---- email_outbox (dedupe + audit of transactional mail) ----
		CREATE TABLE IF NOT EXISTS email_outbox (
			id         BIGSERIAL PRIMARY KEY,
			order_id   BIGINT      NOT NULL REFERENCES orders(id),
			kind       TEXT        NOT NULL,
			to_email   TEXT        NOT NULL,
			sent_at    TIMESTAMPTZ,
			error      TEXT        NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		-- One email of each kind per order (a webhook retry can't double-send).
		CREATE UNIQUE INDEX IF NOT EXISTS email_outbox_order_kind_idx
			ON email_outbox (order_id, kind);
	`)
	return err
}
