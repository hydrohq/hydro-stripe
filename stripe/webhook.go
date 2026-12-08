package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hydrohq/hydrogo/internal/database"
	"github.com/hydrohq/hydrogo/internal/notify"
	"github.com/hydrohq/hydrogo/internal/requestmeta"
	"github.com/hydrohq/hydrogo/internal/security"
	"github.com/hydrohq/hydrogo/modules/commerce"
	commercetransport "github.com/hydrohq/hydrogo/modules/commerce/transport"
)

// WebhookPath is the public endpoint Stripe delivers webhook events to.
// It must be CSRF-exempt because Stripe's HMAC-SHA256 Stripe-Signature header
// is the authentication credential.
const WebhookPath = "/api/v1/payments/stripe/webhook"

const maxWebhookBodyBytes = 1 << 20 // 1 MiB

var defaultLimiter = security.NewAttemptLimiter(10000, 600, time.Minute)

// Confirmer captures the commerce.Service methods Handler uses.
type Confirmer interface {
	ConfirmPayment(ctx context.Context, payment commerce.Payment) (bool, error)
	Order(ctx context.Context, orderID string) (commerce.Order, error)
	OrderWithItems(ctx context.Context, orderID string) (commerce.Order, []commerce.OrderItem, error)
	RecordRefundRequired(ctx context.Context, item commerce.RefundRequired) error
}

// Handler verifies Stripe webhook signatures, settles Checkout Sessions
// idempotently, exposes subscription/portal routes, alerts operators on
// verification anomalies, and runs CheckPending reconciliation for lost webhooks.
type Handler struct {
	Service             Confirmer
	Provider            Provider
	Logger              *slog.Logger
	Notifier            notify.Sender
	Limiter             security.RateLimiter
	OnSubscriptionEvent SubscriptionEventHandler
}

// Routes returns the public Stripe webhook route plus protected subscription and portal routes.
func (h Handler) Routes() []commercetransport.Route {
	return []commercetransport.Route{
		{Pattern: "POST " + WebhookPath, Handler: http.HandlerFunc(h.webhook)},
		{Pattern: "POST " + SubscriptionCheckoutPath, Protected: true, Handler: http.HandlerFunc(h.subscriptionCheckout)},
		{Pattern: "POST " + BillingPortalPath, Protected: true, Handler: http.HandlerFunc(h.billingPortal)},
	}
}

func (h Handler) allow(ctx context.Context, r *http.Request) bool {
	limiter := h.Limiter
	if limiter == nil {
		limiter = defaultLimiter
	}
	ip := requestmeta.ClientIP(r)
	return security.AllowForRequest(limiter, ctx, "stripe-webhook:"+ip)
}

type webhookEvent struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

// VerifySignature validates a Stripe-Signature header (`t=<ts>,v1=<hex>,...`)
// using constant-time HMAC-SHA256 comparison and a timestamp replay window.
func VerifySignature(payload []byte, sigHeader, secret string, now time.Time, tolerance time.Duration) error {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return errors.New("stripe: webhook secret is empty")
	}
	sigHeader = strings.TrimSpace(sigHeader)
	if sigHeader == "" {
		return errors.New("stripe: missing Stripe-Signature header")
	}

	var ts int64
	var hasTS bool
	var v1Sigs [][]byte

	for _, part := range strings.Split(sigHeader, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		key, val := strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1])
		switch key {
		case "t":
			parsed, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return errors.New("stripe: invalid signature timestamp")
			}
			ts = parsed
			hasTS = true
		case "v1":
			decoded, err := hex.DecodeString(val)
			if err == nil {
				v1Sigs = append(v1Sigs, decoded)
			}
		}
	}

	if !hasTS || len(v1Sigs) == 0 {
		return errors.New("stripe: malformed Stripe-Signature header")
	}

	if tolerance > 0 {
		eventTime := time.Unix(ts, 0)
		diff := now.Sub(eventTime)
		if diff < 0 {
			diff = -diff
		}
		if diff > tolerance {
			return errors.New("stripe: webhook timestamp outside tolerance window")
		}
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("."))
	mac.Write(payload)
	expected := mac.Sum(nil)

	for _, candidate := range v1Sigs {
		if hmac.Equal(expected, candidate) {
			return nil
		}
	}
	return errors.New("stripe: webhook signature verification failed")
}

func (h Handler) webhook(w http.ResponseWriter, r *http.Request) {
	if !h.allow(r.Context(), r) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil {
		http.Error(w, "failed to read webhook body", http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBodyBytes {
		http.Error(w, "webhook payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	tolerance := time.Duration(h.Provider.Config.toleranceSeconds()) * time.Second
	if err := VerifySignature(body, r.Header.Get("Stripe-Signature"), h.Provider.Config.WebhookSecret, h.Provider.now(), tolerance); err != nil {
		if h.Logger != nil {
			h.Logger.WarnContext(r.Context(), "stripe webhook rejected", "error", err)
		}
		http.Error(w, "invalid signature", http.StatusBadRequest)
		return
	}

	var event webhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, "invalid webhook json", http.StatusBadRequest)
		return
	}

	switch event.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		var session CheckoutSession
		if err := json.Unmarshal(event.Data.Object, &session); err != nil {
			http.Error(w, "invalid session object", http.StatusBadRequest)
			return
		}
		if session.PaymentStatus != "paid" {
			// Deferred payment (e.g. SEPA/ACH awaiting settlement): wait for async_payment_succeeded.
			w.WriteHeader(http.StatusOK)
			return
		}
		if err := h.settleSession(r.Context(), session); err != nil {
			http.Error(w, "failed to settle session", http.StatusInternalServerError)
			return
		}
	case "checkout.session.expired", "checkout.session.async_payment_failed":
		// Logged cleanly; HydroGo's reservation sweeper releases unpaid stock holds automatically.
		if h.Logger != nil {
			h.Logger.InfoContext(r.Context(), "stripe session expired or failed", "event_id", event.ID, "event_type", event.Type)
		}
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted", "invoice.paid", "invoice.payment_failed":
		if err := h.handleSubscriptionWebhook(r.Context(), event); err != nil {
			http.Error(w, "failed to process subscription event", http.StatusInternalServerError)
			return
		}
	default:
		// Ignore unrelated Stripe events cleanly with 200 OK so Stripe does not retry.
	}

	w.WriteHeader(http.StatusOK)
}

func (h Handler) settleSession(ctx context.Context, session CheckoutSession) error {
	orderID := strings.TrimSpace(session.Metadata["order_id"])
	if orderID == "" {
		orderID = strings.TrimSpace(session.ClientReferenceID)
	}
	if orderID == "" {
		return errors.New("stripe: checkout session missing order reference")
	}

	// Verify currency parity against the stored order before calling ConfirmPayment.
	order, err := h.Service.Order(ctx, orderID)
	if err == nil && order.ID != "" {
		expectedCur := normalizeStripeCurrency(order.Currency)
		gotCur := strings.ToLower(strings.TrimSpace(session.Currency))
		if gotCur != "" && expectedCur != "" && gotCur != expectedCur {
			h.flagAnomaly(ctx, orderID, session, fmt.Sprintf("currency mismatch: got %s expected %s", gotCur, expectedCur))
			return nil
		}
	}

	providerPaymentID := firstNonEmpty(strings.TrimSpace(session.PaymentIntent), strings.TrimSpace(session.ID))
	applied, err := h.Service.ConfirmPayment(ctx, commerce.Payment{
		Provider:          "stripe",
		EventID:           orderID, // matches commerce.Service.Reconcile contract per order
		OrderID:           orderID,
		ProviderPaymentID: providerPaymentID,
		AmountCents:       session.AmountTotal,
	})
	switch {
	case err == nil:
		if applied {
			commercetransport.NotifyOrderPaidAsync(ctx, h.Notifier, h.Service, orderID, "stripe", h.Logger)
			if h.Logger != nil {
				h.Logger.InfoContext(ctx, "stripe payment confirmed",
					"order_id", orderID,
					"session_id", session.ID,
					"payment_intent", providerPaymentID,
					"amount_cents", session.AmountTotal,
				)
			}
		}
		return nil
	case database.IsUniqueViolation(err):
		return nil
	case errors.Is(err, commerce.ErrLatePayment), errors.Is(err, commerce.ErrPaymentAmountMismatch), errors.Is(err, commerce.ErrOrderNotFound):
		// Money arrived for an expired/mismatched/missing order; record for refund + alert operator,
		// and return nil (200 OK) so Stripe stops retrying a permanent condition.
		h.flagAnomaly(ctx, orderID, session, err.Error())
		return nil
	default:
		// Transient database or infrastructure error: return error so webhook HTTP 500 triggers Stripe retry.
		if h.Logger != nil {
			h.Logger.WarnContext(ctx, "stripe settlement transient error", "order_id", orderID, "error", err)
		}
		return err
	}
}

func (h Handler) flagAnomaly(ctx context.Context, orderID string, session CheckoutSession, reason string) {
	if h.Logger != nil {
		h.Logger.ErrorContext(ctx, "stripe verified payment could not be applied cleanly",
			"order_id", orderID,
			"session_id", session.ID,
			"payment_intent", session.PaymentIntent,
			"amount_total", session.AmountTotal,
			"reason", reason,
		)
	}
	if h.Service != nil {
		_ = h.Service.RecordRefundRequired(ctx, commerce.RefundRequired{
			OrderID:     orderID,
			Provider:    "stripe",
			AmountCents: session.AmountTotal,
			Currency:    strings.ToUpper(session.Currency),
			Reason:      reason,
		})
	}
	if h.Notifier != nil {
		_ = h.Notifier.Send(ctx, notify.Message{
			Title: "Stripe settlement anomaly",
			Body: fmt.Sprintf("Order %s paid via Stripe session %s (%d %s) could not settle automatically: %s",
				orderID, session.ID, session.AmountTotal, strings.ToUpper(session.Currency), reason),
		})
	}
}

// CheckPending implements commerce.PendingPaymentChecker: queries Stripe for
// Checkout Sessions on still-pending orders (lost webhook recovery) and settles
// any session whose authoritative state is paid.
func (h Handler) CheckPending(ctx context.Context, orders []commerce.Order) {
	client := h.Provider.client()
	for _, o := range orders {
		if ctx.Err() != nil {
			return
		}
		if o.PaymentStatus != commerce.PaymentPending {
			continue
		}
		sessionID := strings.TrimSpace(o.PaymentRef)
		if !strings.HasPrefix(sessionID, "cs_") {
			continue
		}
		session, err := client.RetrieveCheckoutSession(ctx, sessionID)
		if err != nil {
			if h.Logger != nil {
				h.Logger.WarnContext(ctx, "stripe pending session lookup failed", "order_id", o.ID, "session_id", sessionID, "error", err)
			}
			continue
		}
		if session.PaymentStatus == "paid" {
			if session.ClientReferenceID == "" && session.Metadata["order_id"] == "" {
				if session.Metadata == nil {
					session.Metadata = map[string]string{}
				}
				session.Metadata["order_id"] = o.ID
			}
			_ = h.settleSession(ctx, session)
		}
	}
}
