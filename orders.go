package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// OrderItem is one purchased line, with price + name frozen at purchase time.
type OrderItem struct {
	Name           string `json:"name"`
	Quantity       int    `json:"quantity"`
	UnitPriceCents int    `json:"unitPriceCents"`
}

// OrderStatusView is the PUBLIC, token-addressed view of an order. It omits the
// buyer's email + address (only the name is echoed) so the token leaks nothing
// sensitive beyond what the buyer already typed.
type OrderStatusView struct {
	Status         string      `json:"status"`
	BuyerName      string      `json:"buyerName"`
	Items          []OrderItem `json:"items"`
	TotalCents     int         `json:"totalCents"`
	Currency       string      `json:"currency"`
	Carrier        string      `json:"carrier"`
	TrackingNumber string      `json:"trackingNumber"`
	ShippedAt      *time.Time  `json:"shippedAt"`
	DeliveredAt    *time.Time  `json:"deliveredAt"`
	CreatedAt      time.Time   `json:"createdAt"`
}

// shippingAddress mirrors the ship_* columns.
type shippingAddress struct {
	Line1   string `json:"line1"`
	Line2   string `json:"line2"`
	City    string `json:"city"`
	State   string `json:"state"`
	Postal  string `json:"postal"`
	Country string `json:"country"`
}

// AdminOrder is the shopkeeper's full view of an order.
type AdminOrder struct {
	ID             int64           `json:"id"`
	Status         string          `json:"status"`
	BuyerName      string          `json:"buyerName"`
	BuyerEmail     string          `json:"buyerEmail"`
	Shipping       shippingAddress `json:"shipping"`
	Items          []OrderItem     `json:"items"`
	SubtotalCents  int             `json:"subtotalCents"`
	TotalCents     int             `json:"totalCents"`
	Currency       string          `json:"currency"`
	Carrier        string          `json:"carrier"`
	TrackingNumber string          `json:"trackingNumber"`
	ShippedAt      *time.Time      `json:"shippedAt"`
	DeliveredAt    *time.Time      `json:"deliveredAt"`
	PaidAt         *time.Time      `json:"paidAt"`
	CreatedAt      time.Time       `json:"createdAt"`
	UpdatedAt      time.Time       `json:"updatedAt"`
}

// pricedLine is an internal, server-computed cart line — the ONLY source of
// truth for what gets charged. Never derived from client-sent prices.
type pricedLine struct {
	productID      int64
	name           string
	unitPriceCents int
	quantity       int
	currency       string
}

// ---- POST /checkout (public) ----

func (s *server) handleCheckout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !s.cfg.stripeConfigured() {
		writeError(w, http.StatusServiceUnavailable, "checkout is not available yet")
		return
	}

	var body struct {
		Items []struct {
			ProductID int64 `json:"productId"`
			Quantity  int   `json:"quantity"`
		} `json:"items"`
		Buyer struct {
			Name     string          `json:"name"`
			Email    string          `json:"email"`
			Shipping shippingAddress `json:"shipping"`
		} `json:"buyer"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(body.Items) == 0 {
		writeError(w, http.StatusBadRequest, "your bag is empty")
		return
	}
	name := strings.TrimSpace(body.Buyer.Name)
	email := strings.TrimSpace(body.Buyer.Email)
	if name == "" || !strings.Contains(email, "@") {
		writeError(w, http.StatusBadRequest, "name and a valid email are required")
		return
	}
	if strings.TrimSpace(body.Buyer.Shipping.Line1) == "" ||
		strings.TrimSpace(body.Buyer.Shipping.City) == "" {
		writeError(w, http.StatusBadRequest, "a shipping address is required")
		return
	}

	// Collapse duplicate product ids and validate quantities.
	wanted := map[int64]int{}
	order := []int64{}
	for _, it := range body.Items {
		if it.Quantity <= 0 {
			continue
		}
		if _, seen := wanted[it.ProductID]; !seen {
			order = append(order, it.ProductID)
		}
		wanted[it.ProductID] += it.Quantity
	}
	if len(wanted) == 0 {
		writeError(w, http.StatusBadRequest, "your bag is empty")
		return
	}

	// Recompute every price from the DB. The client's numbers are ignored.
	lines, err := s.priceLines(r.Context(), order, wanted)
	if err != nil {
		if errors.Is(err, errUnavailable) {
			writeError(w, http.StatusConflict, "one of those items is no longer available")
			return
		}
		writeError(w, http.StatusInternalServerError, "checkout failed")
		log.Printf("checkout price: %v", err)
		return
	}

	subtotal := 0
	currency := "usd"
	for _, l := range lines {
		subtotal += l.unitPriceCents * l.quantity
		currency = l.currency
	}

	token, err := newOrderToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "checkout failed")
		log.Printf("checkout token: %v", err)
		return
	}

	// Persist a pending order + its line snapshot in one transaction.
	orderID, err := s.insertPendingOrder(r.Context(), token, name, email, body.Buyer.Shipping, currency, subtotal, lines)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "checkout failed")
		log.Printf("checkout insert: %v", err)
		return
	}

	// Create the Stripe Checkout session and record its id on the order.
	sess, err := s.createCheckoutSession(token, currency, lines)
	if err != nil {
		writeError(w, http.StatusBadGateway, "couldn't reach payment provider")
		log.Printf("checkout stripe: %v", err)
		return
	}
	if _, err := s.pool.Exec(r.Context(),
		`UPDATE orders SET stripe_session_id = $2, updated_at = now() WHERE id = $1`,
		orderID, sess.ID,
	); err != nil {
		log.Printf("checkout save session id: %v", err)
		// Not fatal to the buyer — the webhook can still match on ClientReferenceID.
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"checkoutUrl": sess.URL,
		"orderToken":  token,
	})
}

var errUnavailable = errors.New("product unavailable")

// priceLines loads each wanted product and builds priced lines, rejecting any
// that are missing, inactive, or out of stock.
func (s *server) priceLines(ctx context.Context, order []int64, wanted map[int64]int) ([]pricedLine, error) {
	lines := make([]pricedLine, 0, len(order))
	for _, pid := range order {
		var (
			name     string
			price    int
			currency string
			made     bool
			qty      int
			active   bool
		)
		err := s.pool.QueryRow(ctx, `
			SELECT name, price_cents, currency, made_to_order, qty_on_hand, active
			FROM products WHERE id = $1 AND deleted = FALSE
		`, pid).Scan(&name, &price, &currency, &made, &qty, &active)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errUnavailable
		}
		if err != nil {
			return nil, err
		}
		q := wanted[pid]
		if !active || (!made && qty < q) {
			return nil, errUnavailable
		}
		lines = append(lines, pricedLine{
			productID: pid, name: name, unitPriceCents: price, quantity: q, currency: currency,
		})
	}
	return lines, nil
}

func (s *server) insertPendingOrder(
	ctx context.Context, token, name, email string, ship shippingAddress,
	currency string, subtotal int, lines []pricedLine,
) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var orderID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO orders
			(token, status, buyer_name, buyer_email,
			 ship_line1, ship_line2, ship_city, ship_state, ship_postal, ship_country,
			 currency, subtotal_cents, total_cents)
		VALUES ($1, 'pending', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)
		RETURNING id
	`, token, name, email,
		ship.Line1, ship.Line2, ship.City, ship.State, ship.Postal, defaultCountry(ship.Country),
		currency, subtotal).Scan(&orderID)
	if err != nil {
		return 0, err
	}

	batch := &pgx.Batch{}
	for _, l := range lines {
		batch.Queue(`
			INSERT INTO order_items (order_id, product_id, name_snapshot, unit_price_cents, quantity, line_total_cents)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, orderID, l.productID, l.name, l.unitPriceCents, l.quantity, l.unitPriceCents*l.quantity)
	}
	br := tx.SendBatch(ctx, batch)
	for range lines {
		if _, err := br.Exec(); err != nil {
			br.Close()
			return 0, err
		}
	}
	if err := br.Close(); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return orderID, nil
}

func defaultCountry(c string) string {
	if strings.TrimSpace(c) == "" {
		return "US"
	}
	return c
}

// ---- GET /order/{token} (public) ----

func (s *server) handleOrderByToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/order/")
	if token == "" || strings.Contains(token, "/") {
		writeError(w, http.StatusBadRequest, "invalid order token")
		return
	}

	var (
		view    OrderStatusView
		orderID int64
	)
	err := s.pool.QueryRow(r.Context(), `
		SELECT id, status, buyer_name, total_cents, currency, carrier, tracking_number,
		       shipped_at, delivered_at, created_at
		FROM orders WHERE token = $1
	`, token).Scan(&orderID, &view.Status, &view.BuyerName, &view.TotalCents, &view.Currency,
		&view.Carrier, &view.TrackingNumber, &view.ShippedAt, &view.DeliveredAt, &view.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "lookup failed")
		log.Printf("handleOrderByToken: %v", err)
		return
	}
	items, err := s.orderItems(r.Context(), orderID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "lookup failed")
		log.Printf("handleOrderByToken items: %v", err)
		return
	}
	view.Items = items
	writeJSON(w, http.StatusOK, view)
}

func (s *server) orderItems(ctx context.Context, orderID int64) ([]OrderItem, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name_snapshot, quantity, unit_price_cents
		FROM order_items WHERE order_id = $1 ORDER BY id
	`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]OrderItem, 0, 8)
	for rows.Next() {
		var it OrderItem
		if err := rows.Scan(&it.Name, &it.Quantity, &it.UnitPriceCents); err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// ---- admin ----

func (s *server) handleAdminOrders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	orders, err := s.queryAdminOrders(r.Context(), statusFilter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		log.Printf("handleAdminOrders: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"orders": orders})
}

func (s *server) handleAdminOrderByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/admin/orders/")
	parts := strings.Split(rest, "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid order id")
		return
	}
	// /admin/orders/{id}/shipping
	if len(parts) == 2 && parts[1] == "shipping" {
		if r.Method != http.MethodPatch {
			methodNotAllowed(w, http.MethodPatch)
			return
		}
		s.patchShipping(w, r, id)
		return
	}
	// /admin/orders/{id}
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		o, err := s.queryAdminOrder(r.Context(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "order not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "query failed")
			log.Printf("handleAdminOrderByID: %v", err)
			return
		}
		writeJSON(w, http.StatusOK, o)
		return
	}
	writeError(w, http.StatusNotFound, "not found")
}

var validStatuses = map[string]bool{
	"pending": true, "paid": true, "shipped": true, "delivered": true, "canceled": true,
}

// patchShipping updates status and/or carrier/tracking. A transition into
// `shipped` stamps shipped_at and fires the buyer's shipping-update email;
// `delivered` stamps delivered_at.
func (s *server) patchShipping(w http.ResponseWriter, r *http.Request, id int64) {
	var body struct {
		Status         *string `json:"status"`
		Carrier        *string `json:"carrier"`
		TrackingNumber *string `json:"trackingNumber"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Status != nil && !validStatuses[*body.Status] {
		writeError(w, http.StatusBadRequest, "invalid status")
		return
	}

	// Read current status so we know if this is a transition into shipped.
	var prevStatus string
	if err := s.pool.QueryRow(r.Context(),
		`SELECT status FROM orders WHERE id = $1`, id,
	).Scan(&prevStatus); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "update failed")
		log.Printf("patchShipping read: %v", err)
		return
	}

	_, err := s.pool.Exec(r.Context(), `
		UPDATE orders SET
			status          = COALESCE($2, status),
			carrier         = COALESCE($3, carrier),
			tracking_number = COALESCE($4, tracking_number),
			shipped_at      = CASE WHEN $2 = 'shipped'   AND shipped_at   IS NULL THEN now() ELSE shipped_at   END,
			delivered_at    = CASE WHEN $2 = 'delivered' AND delivered_at IS NULL THEN now() ELSE delivered_at END,
			updated_by      = $5,
			updated_at      = now()
		WHERE id = $1
	`, id, body.Status, body.Carrier, body.TrackingNumber, userEmail(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "update failed")
		log.Printf("patchShipping: %v", err)
		return
	}

	o, err := s.queryAdminOrder(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reload failed")
		log.Printf("patchShipping reload: %v", err)
		return
	}

	// Fire the shipping email on the transition into shipped.
	if body.Status != nil && *body.Status == "shipped" && prevStatus != "shipped" {
		s.sendShippingEmail(context.Background(), o)
	}

	writeJSON(w, http.StatusOK, o)
}

func (s *server) queryAdminOrders(ctx context.Context, statusFilter string) ([]AdminOrder, error) {
	q := `
		SELECT id, status, buyer_name, buyer_email,
		       ship_line1, ship_line2, ship_city, ship_state, ship_postal, ship_country,
		       subtotal_cents, total_cents, currency, carrier, tracking_number,
		       shipped_at, delivered_at, paid_at, created_at, updated_at
		FROM orders`
	args := []any{}
	if statusFilter != "" && validStatuses[statusFilter] {
		q += ` WHERE status = $1`
		args = append(args, statusFilter)
	}
	q += ` ORDER BY created_at DESC`

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	orders := make([]AdminOrder, 0, 32)
	ids := []int64{}
	for rows.Next() {
		o, err := scanAdminOrder(rows)
		if err != nil {
			return nil, err
		}
		orders = append(orders, o)
		ids = append(ids, o.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Attach line items per order.
	for i := range orders {
		items, err := s.orderItems(ctx, orders[i].ID)
		if err != nil {
			return nil, err
		}
		orders[i].Items = items
	}
	return orders, nil
}

func (s *server) queryAdminOrder(ctx context.Context, id int64) (AdminOrder, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, status, buyer_name, buyer_email,
		       ship_line1, ship_line2, ship_city, ship_state, ship_postal, ship_country,
		       subtotal_cents, total_cents, currency, carrier, tracking_number,
		       shipped_at, delivered_at, paid_at, created_at, updated_at
		FROM orders WHERE id = $1
	`, id)
	o, err := scanAdminOrder(row)
	if err != nil {
		return AdminOrder{}, err
	}
	items, err := s.orderItems(ctx, id)
	if err != nil {
		return AdminOrder{}, err
	}
	o.Items = items
	return o, nil
}

// rowScanner is satisfied by both pgx.Row and pgx.Rows.
type rowScanner interface{ Scan(dest ...any) error }

func scanAdminOrder(row rowScanner) (AdminOrder, error) {
	var o AdminOrder
	err := row.Scan(&o.ID, &o.Status, &o.BuyerName, &o.BuyerEmail,
		&o.Shipping.Line1, &o.Shipping.Line2, &o.Shipping.City, &o.Shipping.State, &o.Shipping.Postal, &o.Shipping.Country,
		&o.SubtotalCents, &o.TotalCents, &o.Currency, &o.Carrier, &o.TrackingNumber,
		&o.ShippedAt, &o.DeliveredAt, &o.PaidAt, &o.CreatedAt, &o.UpdatedAt)
	if err != nil {
		return AdminOrder{}, err
	}
	if o.Items == nil {
		o.Items = []OrderItem{}
	}
	return o, nil
}
