package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---- config / DSN ----

func TestDatabaseURLFromDiscrete(t *testing.T) {
	c := config{
		PostgresUser: "app", PostgresPassword: "p@ss word", PostgresServer: "db",
		PostgresPort: "5432", PostgresDB: "things_api", PostgresSSLMode: "prefer",
	}
	got := c.databaseURL()
	want := "host=db port=5432 user=app password=p@ss word dbname=things_api sslmode=prefer"
	if got != want {
		t.Fatalf("dsn mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestDatabaseURLPrefersFullURL(t *testing.T) {
	c := config{DatabaseURL: "postgres://x", PostgresUser: "ignored"}
	if got := c.databaseURL(); got != "postgres://x" {
		t.Fatalf("should prefer DATABASE_URL, got %q", got)
	}
}

func TestDatabaseURLOmitsEmptyPassword(t *testing.T) {
	c := config{PostgresUser: "app", PostgresServer: "db", PostgresPort: "5432", PostgresDB: "things_api", PostgresSSLMode: "prefer"}
	if strings.Contains(c.databaseURL(), "password=") {
		t.Fatalf("password key should be absent when empty: %q", c.databaseURL())
	}
}

func TestStripeAndSMTPConfigured(t *testing.T) {
	if (config{}).stripeConfigured() {
		t.Error("empty config should not be stripeConfigured")
	}
	if !(config{StripeSecretKey: "sk_test_x"}).stripeConfigured() {
		t.Error("a secret key should be stripeConfigured")
	}
	if (config{}).smtpConfigured() {
		t.Error("empty config should not be smtpConfigured")
	}
	if !(config{SMTPHost: "mail"}).smtpConfigured() {
		t.Error("an SMTP host should be smtpConfigured")
	}
}

// ---- tokens ----

func TestNewOrderTokenUniqueAndURLSafe(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		tok, err := newOrderToken()
		if err != nil {
			t.Fatalf("newOrderToken: %v", err)
		}
		if len(tok) < 40 {
			t.Fatalf("token too short: %q", tok)
		}
		if strings.ContainsAny(tok, "/+=") {
			t.Fatalf("token not URL-safe: %q", tok)
		}
		if seen[tok] {
			t.Fatalf("duplicate token: %q", tok)
		}
		seen[tok] = true
	}
}

// ---- helpers ----

func TestUserEmail(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/admin/products", nil)
	r.Header.Set("X-Auth-Request-Email", "shop@tnwks.us")
	if got := userEmail(r); got != "shop@tnwks.us" {
		t.Fatalf("userEmail = %q", got)
	}
}

func TestEnvOr(t *testing.T) {
	t.Setenv("RT_TEST_KEY", "")
	if got := envOr("RT_TEST_KEY", "fallback"); got != "fallback" {
		t.Fatalf("empty env should fall back, got %q", got)
	}
	t.Setenv("RT_TEST_KEY", "set")
	if got := envOr("RT_TEST_KEY", "fallback"); got != "set" {
		t.Fatalf("set env should win, got %q", got)
	}
}

func TestFormatCents(t *testing.T) {
	cases := map[int]string{0: "$0.00", 5: "$0.05", 850: "$8.50", 123456: "$1234.56"}
	for cents, want := range cases {
		if got := formatCents(cents, "usd"); got != want {
			t.Errorf("formatCents(%d) = %q, want %q", cents, got, want)
		}
	}
}

func TestFirstName(t *testing.T) {
	if got := firstName("  Buyer  One "); got != "Buyer" {
		t.Errorf("firstName = %q", got)
	}
	if got := firstName(""); got != "there" {
		t.Errorf("firstName empty = %q", got)
	}
}

// ---- HTTP validation (no DB needed — these branches return before pool use) ----

func TestHealthz(t *testing.T) {
	s := &server{}
	rec := httptest.NewRecorder()
	s.handleHealthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rec.Code)
	}
}

func TestPublicProductsMethodNotAllowed(t *testing.T) {
	s := &server{}
	rec := httptest.NewRecorder()
	s.handlePublicProducts(rec, httptest.NewRequest(http.MethodPost, "/products", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "GET") {
		t.Fatalf("Allow should list GET, got %q", allow)
	}
}

func TestPublicProductByIDInvalid(t *testing.T) {
	s := &server{}
	rec := httptest.NewRecorder()
	s.handlePublicProductByID(rec, httptest.NewRequest(http.MethodGet, "/products/not-a-number", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-numeric id, got %d", rec.Code)
	}
}

func TestAdminProductByIDInvalid(t *testing.T) {
	s := &server{}
	rec := httptest.NewRecorder()
	s.handleAdminProductByID(rec, httptest.NewRequest(http.MethodPatch, "/admin/products/xyz", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestOrderByTokenInvalid(t *testing.T) {
	s := &server{}
	// A token containing a slash (extra path segment) is rejected before the DB.
	rec := httptest.NewRecorder()
	s.handleOrderByToken(rec, httptest.NewRequest(http.MethodGet, "/order/abc/def", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for token with slash, got %d", rec.Code)
	}
}

func TestOrderByTokenMethodNotAllowed(t *testing.T) {
	s := &server{}
	rec := httptest.NewRecorder()
	s.handleOrderByToken(rec, httptest.NewRequest(http.MethodPost, "/order/sometoken", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
}

func TestCheckoutUnavailableWithoutStripe(t *testing.T) {
	s := &server{cfg: config{}} // no Stripe key
	rec := httptest.NewRecorder()
	body := strings.NewReader(`{"items":[{"productId":1,"quantity":1}],"buyer":{"name":"A","email":"a@b.co","shipping":{"line1":"x","city":"y"}}}`)
	s.handleCheckout(rec, httptest.NewRequest(http.MethodPost, "/checkout", body))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when Stripe unconfigured, got %d", rec.Code)
	}
}

func TestCheckoutMethodNotAllowed(t *testing.T) {
	s := &server{cfg: config{}}
	rec := httptest.NewRecorder()
	s.handleCheckout(rec, httptest.NewRequest(http.MethodGet, "/checkout", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
}

func TestStripeWebhookUnconfigured(t *testing.T) {
	s := &server{cfg: config{}} // no webhook secret
	rec := httptest.NewRecorder()
	s.handleStripeWebhook(rec, httptest.NewRequest(http.MethodPost, "/webhooks/stripe", strings.NewReader("{}")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when webhook secret unset, got %d", rec.Code)
	}
}

func TestStripeWebhookBadSignature(t *testing.T) {
	s := &server{cfg: config{StripeWebhookSecret: "whsec_test"}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", strings.NewReader(`{"id":"evt_1"}`))
	req.Header.Set("Stripe-Signature", "t=1,v1=deadbeef")
	s.handleStripeWebhook(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad signature, got %d", rec.Code)
	}
}

func TestAdminReorderMethodNotAllowed(t *testing.T) {
	s := &server{}
	rec := httptest.NewRecorder()
	s.handleAdminReorder(rec, httptest.NewRequest(http.MethodGet, "/admin/products/reorder", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
}

func TestDefaultCountry(t *testing.T) {
	if defaultCountry("  ") != "US" {
		t.Error("blank country should default to US")
	}
	if defaultCountry("CA") != "CA" {
		t.Error("explicit country should be kept")
	}
}

// ---- image processing (pure) ----

func TestProcessImageResizesAndEncodesJPEG(t *testing.T) {
	// A 2000×1000 PNG should downscale to <=1600 on the long side, and the thumb
	// to <=400, both re-encoded as decodable JPEG.
	src := image.NewRGBA(image.Rect(0, 0, 2000, 1000))
	for y := 0; y < 1000; y++ {
		for x := 0; x < 2000; x++ {
			src.Set(x, y, color.RGBA{uint8(x % 256), uint8(y % 256), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		t.Fatalf("encode source: %v", err)
	}

	full, thumb, err := processImage(buf.Bytes())
	if err != nil {
		t.Fatalf("processImage: %v", err)
	}
	assertMaxDim(t, "full", full, maxFullDimension)
	assertMaxDim(t, "thumb", thumb, maxThumbDimension)
}

func TestProcessImageRejectsNonImage(t *testing.T) {
	if _, _, err := processImage([]byte("this is not an image")); err == nil {
		t.Fatal("expected an error decoding non-image bytes")
	}
}

func assertMaxDim(t *testing.T, label string, jpegBytes []byte, maxDim int) {
	t.Helper()
	img, format, err := image.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		t.Fatalf("%s: decode: %v", label, err)
	}
	if format != "jpeg" {
		t.Fatalf("%s: expected jpeg, got %s", label, format)
	}
	b := img.Bounds()
	if b.Dx() > maxDim || b.Dy() > maxDim {
		t.Fatalf("%s: %dx%d exceeds max %d", label, b.Dx(), b.Dy(), maxDim)
	}
}
