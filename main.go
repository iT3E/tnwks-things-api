// Command tnwks-things-api is the write-backend for the shop's
// storefront on the sites platform (sites.tnwks.us/things/).
//
// The frontend is an otherwise-static Angular SPA. This service holds the
// mutable state a shop needs: products + their images, orders, and shipping
// status. It also brokers payment via Stripe Checkout.
//
// Unlike the sibling packing-api (which is entirely private), this service has
// BOTH a public and an admin surface, split by URL prefix:
//
//   - Public (anonymous buyers): everything NOT under /admin — browse the
//     catalog, view a product + its images, create a Stripe Checkout session,
//     receive the Stripe webhook, and read one order's status by its opaque
//     token.
//   - Admin (the shopkeeper): everything under /admin/* — manage products,
//     upload images, view orders, update shipping.
//
// The split is enforced at the CLUSTER INGRESS, not here: two Ingress objects
// point at this one Service — a public one for the bare paths and an
// oauth2-proxy-gated one for /things/api/admin/*. So by the time an
// /admin request lands here it is already authenticated; we read the
// X-Auth-Request-Email header oauth2-proxy injects purely to stamp "who touched
// this". Public handlers never read that header (a public request could forge
// it, since the public ingress doesn't strip it).
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stripe/stripe-go/v87"
)

// server carries the shared dependencies every handler needs.
type server struct {
	pool   *pgxpool.Pool
	cfg    config
	mailer *mailer
}

func main() {
	ctx := context.Background()

	cfg := loadConfig()

	pool, err := pgxpool.New(ctx, cfg.databaseURL())
	if err != nil {
		log.Fatalf("connect postgres: %v", err)
	}
	defer pool.Close()

	// Postgres may still be starting (or the pod raced the DB) — retry the
	// first ping rather than crash-looping the pod on a cold cluster.
	if err := waitForDB(ctx, pool); err != nil {
		log.Fatalf("postgres never became ready: %v", err)
	}

	s := &server{pool: pool, cfg: cfg, mailer: newMailer(cfg)}

	if err := s.migrate(ctx); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	// Configure the Stripe SDK once. Empty in local dev without a key; the
	// checkout/webhook handlers guard on cfg.stripeConfigured().
	if cfg.StripeSecretKey != "" {
		stripe.Key = cfg.StripeSecretKey
	}

	addr := ":" + cfg.Port
	log.Printf("things-api listening on %s", addr)
	srv := &http.Server{
		Addr:              addr,
		Handler:           logRequests(s.routes()),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}

// routes wires the mux. The ingress strips the /things/api prefix, so
// the service sees bare paths. Admin routes live under /admin/* so the gated
// ingress can select them by prefix; ServeMux longest-prefix matching keeps the
// more specific admin/static routes ahead of the catch-alls.
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", s.handleHealthz)

	// ---- public ----
	mux.HandleFunc("/products", s.handlePublicProducts)     // GET list
	mux.HandleFunc("/products/", s.handlePublicProductByID) // GET one / its images
	mux.HandleFunc("/checkout", s.handleCheckout)           // POST
	mux.HandleFunc("/webhooks/stripe", s.handleStripeWebhook)
	mux.HandleFunc("/order/", s.handleOrderByToken) // GET status by token

	// ---- admin (gated by ingress) ----
	mux.HandleFunc("/admin/products", s.handleAdminProducts)        // GET list, POST create
	mux.HandleFunc("/admin/products/reorder", s.handleAdminReorder) // POST
	mux.HandleFunc("/admin/products/", s.handleAdminProductByID)    // PATCH/DELETE, images subpaths
	mux.HandleFunc("/admin/orders", s.handleAdminOrders)            // GET list
	mux.HandleFunc("/admin/orders/", s.handleAdminOrderByID)        // GET one, PATCH shipping

	return mux
}

func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func waitForDB(ctx context.Context, pool *pgxpool.Pool) error {
	var lastErr error
	for i := 0; i < 30; i++ {
		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := pool.Ping(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		log.Printf("waiting for postgres (%d/30): %v", i+1, err)
		time.Sleep(2 * time.Second)
	}
	return lastErr
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
