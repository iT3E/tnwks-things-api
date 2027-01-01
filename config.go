package main

import (
	"os"
	"strings"
)

// config holds everything the service reads from the environment at startup.
type config struct {
	Port string

	// Postgres — either a full DATABASE_URL, or the discrete POSTGRES_* vars
	// the CNPG-reflected secret exposes (matching how packing-api consumes it).
	DatabaseURL      string
	PostgresUser     string
	PostgresPassword string
	PostgresServer   string
	PostgresPort     string
	PostgresDB       string
	PostgresSSLMode  string

	// Stripe. Test-mode keys during development; live keys are a drop-in swap.
	StripeSecretKey     string
	StripeWebhookSecret string

	// Public base URL the storefront is served under, used to build the Stripe
	// success/cancel URLs and the tracking links in emails, e.g.
	// "https://sites.tnwks.us/things".
	PublicBaseURL string

	// SMTP — reuses the cluster's shared mail creds. Empty disables email.
	SMTPHost     string
	SMTPPort     string
	SMTPUsername string
	SMTPPassword string
	SMTPFrom     string
}

func loadConfig() config {
	return config{
		Port: envOr("PORT", "8080"),

		DatabaseURL:      os.Getenv("DATABASE_URL"),
		PostgresUser:     envOr("POSTGRES_USER", "app"),
		PostgresPassword: os.Getenv("POSTGRES_PASSWORD"),
		PostgresServer:   envOr("POSTGRES_SERVER", "things-api-pg-rw.databases.svc.cluster.local"),
		PostgresPort:     envOr("POSTGRES_PORT", "5432"),
		PostgresDB:       envOr("POSTGRES_DB", "things_api"),
		PostgresSSLMode:  envOr("POSTGRES_SSLMODE", "prefer"),

		StripeSecretKey:     os.Getenv("STRIPE_SECRET_KEY"),
		StripeWebhookSecret: os.Getenv("STRIPE_WEBHOOK_SECRET"),

		PublicBaseURL: strings.TrimRight(envOr("PUBLIC_BASE_URL", "http://localhost:4200/things"), "/"),

		SMTPHost:     os.Getenv("SMTP_HOST"),
		SMTPPort:     envOr("SMTP_PORT", "587"),
		SMTPUsername: os.Getenv("SMTP_USERNAME"),
		SMTPPassword: os.Getenv("SMTP_PASSWORD"),
		SMTPFrom:     envOr("SMTP_FROM", "Things <things@tnwks.us>"),
	}
}

// databaseURL builds a libpq key/value DSN. It prefers a full DATABASE_URL, else
// assembles one from the discrete POSTGRES_* vars. key/value form avoids having
// to percent-encode a password with URL-unsafe characters (as CNPG can emit).
func (c config) databaseURL() string {
	if c.DatabaseURL != "" {
		return c.DatabaseURL
	}
	var b strings.Builder
	b.WriteString("host=" + c.PostgresServer)
	b.WriteString(" port=" + c.PostgresPort)
	b.WriteString(" user=" + c.PostgresUser)
	if c.PostgresPassword != "" {
		b.WriteString(" password=" + c.PostgresPassword)
	}
	b.WriteString(" dbname=" + c.PostgresDB)
	b.WriteString(" sslmode=" + c.PostgresSSLMode)
	return b.String()
}

// stripeConfigured reports whether we have enough to talk to Stripe.
func (c config) stripeConfigured() bool {
	return c.StripeSecretKey != ""
}

// smtpConfigured reports whether outbound email is possible.
func (c config) smtpConfigured() bool {
	return c.SMTPHost != ""
}
