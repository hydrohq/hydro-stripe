package stripe

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func signSubWebhook(payload []byte, secret string, ts time.Time) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts.Unix(), 10)))
	mac.Write([]byte("."))
	mac.Write(payload)
	return "t=" + strconv.FormatInt(ts.Unix(), 10) + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

func TestStripeSubscriptionCheckoutPortalAndCancel(t *testing.T) {
	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("mode") != "subscription" || r.Form.Get("line_items[0][price]") != "price_pro" {
				t.Fatalf("unexpected subscription form: %v", r.Form)
			}
			_ = json.NewEncoder(w).Encode(CheckoutSession{ID: "cs_sub_1", URL: "https://checkout.stripe.com/c/pay/cs_sub_1"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/billing_portal/sessions":
			_ = json.NewEncoder(w).Encode(BillingPortalSession{ID: "bps_1", URL: "https://billing.stripe.com/p/session/bps_1"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions/sub_1":
			_ = json.NewEncoder(w).Encode(Subscription{ID: "sub_1", Status: "active", CancelAtPeriodEnd: true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := Config{
		SecretKey:     "sk_test_123",
		WebhookSecret: "whsec_test_123",
		SuccessURL:    "https://app.example.test/billing/success",
		CancelURL:     "https://app.example.test/billing/cancel",
		APIBaseURL:    srv.URL,
	}
	handler := Handler{Provider: Provider{Config: cfg}}

	req := httptest.NewRequest(http.MethodPost, SubscriptionCheckoutPath, bytes.NewBufferString(`{"price_id":"price_pro","customer_email":"founder@example.test","trial_period_days":14}`))
	rec := httptest.NewRecorder()
	handler.subscriptionCheckout(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cs_sub_1") {
		t.Fatalf("subscription checkout status=%d body=%s", rec.Code, rec.Body.String())
	}

	portalReq := httptest.NewRequest(http.MethodPost, BillingPortalPath, bytes.NewBufferString(`{"customer_id":"cus_123"}`))
	portalRec := httptest.NewRecorder()
	handler.billingPortal(portalRec, portalReq)
	if portalRec.Code != http.StatusOK || !strings.Contains(portalRec.Body.String(), "bps_1") {
		t.Fatalf("billing portal status=%d body=%s", portalRec.Code, portalRec.Body.String())
	}

	sub, err := NewClient(cfg).CancelSubscription(context.Background(), "sub_1", true)
	if err != nil || !sub.CancelAtPeriodEnd {
		t.Fatalf("cancel subscription = %+v err=%v", sub, err)
	}
	if len(seenPaths) != 3 {
		t.Fatalf("expected 3 stripe API calls, got %v", seenPaths)
	}
}

func TestStripeSubscriptionWebhookEvents(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var received []SubscriptionEvent

	cfg := Config{SecretKey: "sk_test_123", WebhookSecret: "whsec_test_123"}
	handler := Handler{
		Provider: Provider{Config: cfg, Now: func() time.Time { return now }},
		OnSubscriptionEvent: func(_ context.Context, evt SubscriptionEvent) error {
			received = append(received, evt)
			return nil
		},
	}

	payload := []byte(`{"id":"evt_sub_1","type":"customer.subscription.updated","data":{"object":{"id":"sub_99","customer":"cus_99","status":"active","current_period_end":1702592000,"cancel_at_period_end":false,"metadata":{"tenant_id":"t_1"}}}}`)
	req := httptest.NewRequest(http.MethodPost, WebhookPath, bytes.NewReader(payload))
	req.Header.Set("Stripe-Signature", signSubWebhook(payload, cfg.WebhookSecret, now))
	rec := httptest.NewRecorder()
	handler.webhook(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subscription webhook status=%d body=%s", rec.Code, rec.Body.String())
	}

	invPayload := []byte(`{"id":"evt_inv_1","type":"invoice.payment_failed","data":{"object":{"id":"in_1","customer":"cus_99","subscription":"sub_99","status":"open","amount_paid":0,"currency":"usd"}}}`)
	invReq := httptest.NewRequest(http.MethodPost, WebhookPath, bytes.NewReader(invPayload))
	invReq.Header.Set("Stripe-Signature", signSubWebhook(invPayload, cfg.WebhookSecret, now))
	invRec := httptest.NewRecorder()
	handler.webhook(invRec, invReq)
	if invRec.Code != http.StatusOK {
		t.Fatalf("invoice webhook status=%d body=%s", invRec.Code, invRec.Body.String())
	}

	if len(received) != 2 || received[0].SubscriptionID != "sub_99" || received[1].InvoiceID != "in_1" {
		t.Fatalf("unexpected received events: %+v", received)
	}
}
