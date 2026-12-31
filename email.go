package main

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/wneessen/go-mail"
)

// mailer sends the two transactional emails. It's a thin wrapper over go-mail
// configured from the cluster SMTP creds. When SMTP isn't configured (local
// dev), send() logs and no-ops so the rest of the flow still works.
type mailer struct {
	cfg config
}

func newMailer(cfg config) *mailer {
	return &mailer{cfg: cfg}
}

// sendConfirmationEmail emails the buyer that their order is paid, with the
// tracking link. Outbox-gated: the unique (order_id, kind) index means a webhook
// retry can't double-send.
func (s *server) sendConfirmationEmail(ctx context.Context, o AdminOrder, token string) {
	if !s.claimOutbox(ctx, o.ID, "confirmation", o.BuyerEmail) {
		return
	}
	link := s.cfg.PublicBaseURL + "/order/" + token
	subject := "Thank you for your order from Things! 🌈"
	body := fmt.Sprintf(
		"Hi %s,\n\n"+
			"Thank you so much for your order! We are so excited. 💖\n\n"+
			"%s\n"+
			"Total: %s\n\n"+
			"You can check on your order any time here:\n%s\n\n"+
			"We'll email you again as soon as it ships.\n\n"+
			"— Things",
		firstName(o.BuyerName), itemLines(o.Items), formatCents(o.TotalCents, o.Currency), link,
	)
	err := s.mailer.send(ctx, o.BuyerEmail, subject, body)
	s.markSent(ctx, o.ID, "confirmation", errString(err))
}

// sendShippingEmail emails the buyer that their order shipped, with carrier +
// tracking. Outbox-gated the same way.
func (s *server) sendShippingEmail(ctx context.Context, o AdminOrder) {
	token, err := s.orderToken(ctx, o.ID)
	if err != nil {
		log.Printf("sendShippingEmail token: %v", err)
		return
	}
	if !s.claimOutbox(ctx, o.ID, "shipping_update", o.BuyerEmail) {
		return
	}
	link := s.cfg.PublicBaseURL + "/order/" + token
	subject := "Your Things order is on its way! 📦"
	tracking := ""
	if o.TrackingNumber != "" {
		carrier := o.Carrier
		if carrier == "" {
			carrier = "the carrier"
		}
		tracking = fmt.Sprintf("It's shipping via %s. Tracking number: %s\n\n", carrier, o.TrackingNumber)
	}
	body := fmt.Sprintf(
		"Hi %s,\n\n"+
			"Great news — your order just shipped! 🎉\n\n"+
			"%s"+
			"Follow along here:\n%s\n\n"+
			"— Things",
		firstName(o.BuyerName), tracking, link,
	)
	err = s.mailer.send(ctx, o.BuyerEmail, subject, body)
	s.markSent(ctx, o.ID, "shipping_update", errString(err))
}

// claimOutbox atomically reserves the (order, kind) email slot. Returns true if
// this caller won the slot (should send), false if it was already claimed.
func (s *server) claimOutbox(ctx context.Context, orderID int64, kind, to string) bool {
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO email_outbox (order_id, kind, to_email) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		orderID, kind, to,
	)
	if err != nil {
		log.Printf("claimOutbox: %v", err)
		return false
	}
	return tag.RowsAffected() > 0
}

// markSent records the send result on the outbox row.
func (s *server) markSent(ctx context.Context, orderID int64, kind, sendErr string) {
	if sendErr == "" {
		_, _ = s.pool.Exec(ctx,
			`UPDATE email_outbox SET sent_at = now(), error = '' WHERE order_id = $1 AND kind = $2`,
			orderID, kind)
		return
	}
	_, _ = s.pool.Exec(ctx,
		`UPDATE email_outbox SET error = $3 WHERE order_id = $1 AND kind = $2`,
		orderID, kind, sendErr)
}

// send delivers one plaintext email, returning any error. Callers record the
// outcome on the outbox row and never propagate it — a mail hiccup must not fail
// the webhook 200 or the admin request. When SMTP isn't configured (local dev)
// it logs and returns nil so dev flows treat the email as handled.
func (m *mailer) send(ctx context.Context, to, subject, body string) error {
	if !m.cfg.smtpConfigured() {
		log.Printf("email (SMTP not configured) → %s: %s", to, subject)
		return nil
	}
	msg := mail.NewMsg()
	if err := msg.From(m.cfg.SMTPFrom); err != nil {
		return err
	}
	if err := msg.To(to); err != nil {
		return err
	}
	msg.Subject(subject)
	msg.SetBodyString(mail.TypeTextPlain, body)

	port, _ := strconv.Atoi(m.cfg.SMTPPort)
	client, err := mail.NewClient(m.cfg.SMTPHost,
		mail.WithPort(port),
		mail.WithSMTPAuth(mail.SMTPAuthPlain),
		mail.WithUsername(m.cfg.SMTPUsername),
		mail.WithPassword(m.cfg.SMTPPassword),
		mail.WithTLSPolicy(mail.TLSOpportunistic),
	)
	if err != nil {
		return err
	}
	if err := client.DialAndSendWithContext(ctx, msg); err != nil {
		log.Printf("email send → %s: %v", to, err)
		return err
	}
	log.Printf("emailed %s: %s", to, subject)
	return nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ---- small formatting helpers ----

func firstName(full string) string {
	full = strings.TrimSpace(full)
	if full == "" {
		return "there"
	}
	return strings.Fields(full)[0]
}

func itemLines(items []OrderItem) string {
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "  • %d × %s\n", it.Quantity, it.Name)
	}
	return b.String()
}

func formatCents(cents int, currency string) string {
	sym := "$"
	if strings.ToLower(currency) != "usd" {
		sym = strings.ToUpper(currency) + " "
	}
	return fmt.Sprintf("%s%d.%02d", sym, cents/100, cents%100)
}
