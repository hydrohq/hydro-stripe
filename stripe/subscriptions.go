package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hydrohq/hydrogo/internal/notify"
)

const (
	// SubscriptionCheckoutPath creates a Stripe Checkout Session in subscription mode.
	SubscriptionCheckoutPath = "/api/v1/payments/stripe/subscriptions/checkout"
	// BillingPortalPath creates a self-serve Stripe Billing Portal session.
	BillingPortalPath = "/api/v1/payments/stripe/billing-portal"

	maxSubscriptionJSONBytes = 16 << 10
)

// SubscriptionEvent normalizes Stripe subscription and recurring invoice webhook events.
type SubscriptionEvent struct {
	EventID           string            `json:"event_id"`
	Type              string            `json:"type"`
	SubscriptionID    string            `json:"subscription_id"`
	CustomerID        string            `json:"customer_id"`
	Status            string            `json:"status,omitempty"`
	InvoiceID         string            `json:"invoice_id,omitempty"`
	AmountPaidCents   int64             `json:"amount_paid_cents,omitempty"`
	Currency          string            `json:"currency,omitempty"`
	CurrentPeriodEnd  int64             `json:"current_period_end,omitempty"`
	CancelAtPeriodEnd bool              `json:"cancel_at_period_end,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
}

// SubscriptionEventHandler receives verified Stripe subscription/invoice lifecycle events.
type SubscriptionEventHandler func(ctx context.Context, evt SubscriptionEvent) error

func (h Handler) subscriptionCheckout(w http.ResponseWriter, r *http.Request) {
	if !h.Provider.Config.Enabled() {
		http.Error(w, "stripe is not configured", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		PriceID           string            `json:"price_id"`
		Quantity          int               `json:"quantity"`
		CustomerEmail     string            `json:"customer_email"`
		CustomerID        string            `json:"customer_id"`
		ClientReferenceID string            `json:"client_reference_id"`
		SuccessURL        string            `json:"success_url"`
		CancelURL         string            `json:"cancel_url"`
		TrialPeriodDays   int               `json:"trial_period_days"`
		Metadata          map[string]string `json:"metadata"`
	}
	if err := decodeBoundedJSON(r.Body, &req, maxSubscriptionJSONBytes); err != nil {
		http.Error(w, "invalid request json", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.PriceID) == "" {
		http.Error(w, "price_id is required", http.StatusBadRequest)
		return
	}
	successURL := firstNonEmpty(strings.TrimSpace(req.SuccessURL), h.Provider.Config.SuccessURL)
	cancelURL := firstNonEmpty(strings.TrimSpace(req.CancelURL), h.Provider.Config.CancelURL)
	if successURL == "" || cancelURL == "" {
		http.Error(w, "success_url and cancel_url are required", http.StatusBadRequest)
		return
	}
	session, err := h.Provider.client().CreateSubscriptionCheckoutSession(r.Context(), CreateSubscriptionCheckoutParams{
		PriceID:           req.PriceID,
		Quantity:          req.Quantity,
		CustomerEmail:     req.CustomerEmail,
		CustomerID:        req.CustomerID,
		ClientReferenceID: req.ClientReferenceID,
		SuccessURL:        withSessionPlaceholder(successURL),
		CancelURL:         cancelURL,
		TrialPeriodDays:   req.TrialPeriodDays,
		Metadata:          req.Metadata,
	}, "hydro-sub-"+randomHex(8))
	if err != nil {
		http.Error(w, "failed to create subscription checkout session", http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": session.ID, "url": session.URL})
}

func (h Handler) billingPortal(w http.ResponseWriter, r *http.Request) {
	if !h.Provider.Config.Enabled() {
		http.Error(w, "stripe is not configured", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		CustomerID string `json:"customer_id"`
		ReturnURL  string `json:"return_url"`
	}
	if err := decodeBoundedJSON(r.Body, &req, maxSubscriptionJSONBytes); err != nil {
		http.Error(w, "invalid request json", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.CustomerID) == "" {
		http.Error(w, "customer_id is required", http.StatusBadRequest)
		return
	}
	returnURL := firstNonEmpty(strings.TrimSpace(req.ReturnURL), h.Provider.Config.SuccessURL)
	session, err := h.Provider.client().CreateBillingPortalSession(r.Context(), req.CustomerID, returnURL)
	if err != nil {
		http.Error(w, "failed to create billing portal session", http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": session.ID, "url": session.URL})
}

func (h Handler) handleSubscriptionWebhook(ctx context.Context, event webhookEvent) error {
	var evt SubscriptionEvent
	evt.EventID = event.ID
	evt.Type = event.Type

	switch event.Type {
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
		var sub Subscription
		if err := json.Unmarshal(event.Data.Object, &sub); err != nil {
			return err
		}
		evt.SubscriptionID = sub.ID
		evt.CustomerID = sub.Customer
		evt.Status = sub.Status
		evt.CurrentPeriodEnd = sub.CurrentPeriodEnd
		evt.CancelAtPeriodEnd = sub.CancelAtPeriodEnd
		evt.Metadata = sub.Metadata
	case "invoice.paid", "invoice.payment_failed":
		var inv struct {
			ID           string            `json:"id"`
			Customer     string            `json:"customer"`
			Subscription string            `json:"subscription"`
			Status       string            `json:"status"`
			AmountPaid   int64             `json:"amount_paid"`
			Currency     string            `json:"currency"`
			Metadata     map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal(event.Data.Object, &inv); err != nil {
			return err
		}
		evt.InvoiceID = inv.ID
		evt.CustomerID = inv.Customer
		evt.SubscriptionID = inv.Subscription
		evt.Status = inv.Status
		evt.AmountPaidCents = inv.AmountPaid
		evt.Currency = inv.Currency
		evt.Metadata = inv.Metadata

		if event.Type == "invoice.payment_failed" {
			if h.Logger != nil {
				h.Logger.WarnContext(ctx, "stripe subscription invoice payment failed",
					"invoice_id", inv.ID,
					"subscription_id", inv.Subscription,
					"customer_id", inv.Customer,
				)
			}
			if h.Notifier != nil {
				_ = h.Notifier.Send(ctx, notify.Message{
					Title: "Stripe subscription payment failed",
					Body:  fmt.Sprintf("Invoice %s (subscription %s, customer %s) failed payment.", inv.ID, inv.Subscription, inv.Customer),
				})
			}
		}
	}

	if h.OnSubscriptionEvent != nil {
		return h.OnSubscriptionEvent(ctx, evt)
	}
	return nil
}

func decodeBoundedJSON(r io.Reader, dst any, limit int64) error {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(data)) > limit {
		return fmt.Errorf("request body too large or unreadable")
	}
	return json.Unmarshal(data, dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
