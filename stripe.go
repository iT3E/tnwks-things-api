package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/checkout/session"
	"github.com/stripe/stripe-go/v87/webhook"
)

// createCheckoutSession builds a Stripe Checkout session for the priced lines.
// Amounts come from `lines` (server-recomputed from the DB), never the client.
// We use inline PriceData so no pre-created Stripe Prices are needed — the price
// is always whatever the product row said at checkout time.
func (s *server) createCheckoutSession(token, currency string, lines []pricedLine) (*stripe.CheckoutSession, error) {
	lineItems := make([]*stripe.CheckoutSessionLineItemParams, 0, len(lines))
	for _, l := range lines {
		lineItems = append(lineItems, &stripe.CheckoutSessionLineItemParams{
			Quantity: stripe.Int64(int64(l.quantity)),
			PriceData: &stripe.CheckoutSessionLineItemPriceDataParams{
				Currency:   stripe.String(currency),
				UnitAmount: stripe.Int64(int64(l.unitPriceCents)),
				ProductData: &stripe.CheckoutSessionLineItemPriceDataProductDataParams{
					Name: stripe.String(l.name),
				},
			},
		})
	}

	params := &stripe.CheckoutSessionParams{
		Mode:              stripe.String(string(stripe.CheckoutSessionModePayment)),
		LineItems:         lineItems,
		ClientReferenceID: stripe.String(token),
		SuccessURL:        stripe.String(s.cfg.PublicBaseURL + "/order/" + token + "?paid=1"),
		CancelURL:         stripe.String(s.cfg.PublicBaseURL + "/cart"),
	}
	// Carry the token in metadata too, as a belt-and-suspenders match key.
	params.AddMetadata("order_token", token)

	return session.New(params)
}

// handleStripeWebhook receives Stripe events. It is PUBLIC (Stripe's servers
// must reach it) and secured by signature verification, not the ingress. The
// handler is idempotent via two guards: the stripe_events ledger (dedupe by
// event id) and the `status = 'pending'` conditional update (dedupe by order
// state). It always returns 200 for a verified event so Stripe stops retrying.
func (s *server) handleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.cfg.StripeWebhookSecret == "" {
		// Not configured — accept nothing rather than trust an unsigned body.
		writeError(w, http.StatusServiceUnavailable, "webhook not configured")
		return
	}

	// Read the RAW body (signature is computed over the exact bytes).
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "payload too large")
		return
	}
	// Verify the signature. We ignore the API-version match: stripe-go pins a
	// specific API version, but a webhook endpoint's version is configured
	// independently in the Stripe dashboard, and we only read stable fields
	// (id, client_reference_id, payment_intent). Without this, a version skew
	// would reject legitimate events.
	event, err := webhook.ConstructEventWithOptions(
		payload, r.Header.Get("Stripe-Signature"), s.cfg.StripeWebhookSecret,
		webhook.ConstructEventOptions{IgnoreAPIVersionMismatch: true},
	)
	if err != nil {
		writeError(w, http.StatusBadRequest, "signature verification failed")
		return
	}

	// Idempotency guard #2: record the event id; a replay inserts 0 rows.
	tag, err := s.pool.Exec(r.Context(),
		`INSERT INTO stripe_events (event_id, type) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		event.ID, string(event.Type),
	)
	if err != nil {
		// Don't ack — let Stripe retry after a transient DB error.
		writeError(w, http.StatusInternalServerError, "storage error")
		log.Printf("webhook ledger: %v", err)
		return
	}
	if tag.RowsAffected() == 0 {
		// Already processed — ack and stop.
		writeJSON(w, http.StatusOK, map[string]bool{"received": true})
		return
	}

	switch event.Type {
	case "checkout.session.completed":
		if err := s.fulfillCheckout(r.Context(), event.Data.Raw); err != nil {
			// We already recorded the event id, but a fulfillment failure should
			// still retry — remove the ledger row so the retry re-processes.
			if _, delErr := s.pool.Exec(r.Context(),
				`DELETE FROM stripe_events WHERE event_id = $1`, event.ID); delErr != nil {
				log.Printf("webhook ledger rollback: %v", delErr)
			}
			writeError(w, http.StatusInternalServerError, "fulfillment failed")
			log.Printf("fulfillCheckout: %v", err)
			return
		}
	default:
		// Unhandled event types are fine — we acked via the ledger insert.
	}

	writeJSON(w, http.StatusOK, map[string]bool{"received": true})
}

// fulfillCheckout marks the order paid (idempotently) and sends the buyer's
// confirmation email. Matches the order by Stripe session id, falling back to
// the client_reference_id (our token).
func (s *server) fulfillCheckout(ctx context.Context, raw []byte) error {
	var cs stripe.CheckoutSession
	if err := json.Unmarshal(raw, &cs); err != nil {
		return err
	}

	// Flip pending → paid in one shot; the WHERE status='pending' clause makes a
	// duplicate delivery a no-op. RETURNING id tells us whether we transitioned.
	var orderID int64
	err := s.pool.QueryRow(ctx, `
		UPDATE orders
		SET status = 'paid', paid_at = now(),
		    stripe_payment_intent = $2,
		    stripe_session_id = CASE WHEN stripe_session_id = '' THEN $1 ELSE stripe_session_id END,
		    updated_at = now()
		WHERE (stripe_session_id = $1 OR token = $3) AND status = 'pending'
		RETURNING id
	`, cs.ID, paymentIntentID(&cs), cs.ClientReferenceID).Scan(&orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Either unknown session or already-paid — both are safe no-ops.
		return nil
	}
	if err != nil {
		return err
	}

	// Decrement stock for non-made-to-order lines (best-effort, guarded).
	if _, err := s.pool.Exec(ctx, `
		UPDATE products p
		SET qty_on_hand = GREATEST(0, p.qty_on_hand - oi.quantity)
		FROM order_items oi
		WHERE oi.order_id = $1 AND oi.product_id = p.id AND p.made_to_order = FALSE
	`, orderID); err != nil {
		log.Printf("fulfillCheckout stock: %v", err)
	}

	// Send confirmation (outbox-gated so a retry won't double-send).
	o, err := s.queryAdminOrder(ctx, orderID)
	if err != nil {
		log.Printf("fulfillCheckout reload: %v", err)
		return nil // order is paid; email is best-effort
	}
	token, _ := s.orderToken(ctx, orderID)
	s.sendConfirmationEmail(ctx, o, token)
	return nil
}

// paymentIntentID safely extracts the PI id from a checkout session.
func paymentIntentID(cs *stripe.CheckoutSession) string {
	if cs.PaymentIntent != nil {
		return cs.PaymentIntent.ID
	}
	return ""
}

// orderToken fetches an order's public token by id.
func (s *server) orderToken(ctx context.Context, orderID int64) (string, error) {
	var token string
	err := s.pool.QueryRow(ctx, `SELECT token FROM orders WHERE id = $1`, orderID).Scan(&token)
	return token, err
}
