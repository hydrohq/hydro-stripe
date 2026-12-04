package stripe

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hydrohq/hydrogo/internal/config"
	"github.com/hydrohq/hydrogo/internal/notify"
	"github.com/hydrohq/hydrogo/modules/commerce"
	commercetransport "github.com/hydrohq/hydrogo/modules/commerce/transport"
)

type fakeConfirmer struct {
	orders         map[string]commerce.Order
	seenEvents     map[string]bool
	confirmed      []commerce.Payment
	refundRequired []commerce.RefundRequired
	confirmErr     error
	confirmApplied bool
}

func newFakeConfirmer() *fakeConfirmer {
	return &fakeConfirmer{
		orders:         map[string]commerce.Order{},
		seenEvents:     map[string]bool{},
		confirmApplied: true,
	}
}

func (f *fakeConfirmer) ConfirmPayment(_ context.Context, p commerce.Payment) (bool, error) {
	if f.confirmErr != nil {
		return false, f.confirmErr
	}
	key := p.Provider + ":" + p.EventID
	if f.seenEvents[key] {
		return false, nil
	}
	f.seenEvents[key] = true
	f.confirmed = append(f.confirmed, p)
	if o, ok := f.orders[p.OrderID]; ok {
		o.PaymentStatus = commerce.PaymentPaid
		f.orders[p.OrderID] = o
	}
	return f.confirmApplied, nil
}

func (f *fakeConfirmer) Order(_ context.Context, orderID string) (commerce.Order, error) {
	o, ok := f.orders[orderID]
	if !ok {
		return commerce.Order{}, errors.New("not found")
	}
	return o, nil
}

func (f *fakeConfirmer) OrderWithItems(ctx context.Context, orderID string) (commerce.Order, []commerce.OrderItem, error) {
	o, err := f.Order(ctx, orderID)
	return o, nil, err
}

func (f *fakeConfirmer) RecordRefundRequired(_ context.Context, item commerce.RefundRequired) error {
	f.refundRequired = append(f.refundRequired, item)
	return nil
}

type fakeNotifier struct {
	mu       sync.Mutex
	messages []notify.Message
}

func (f *fakeNotifier) Send(_ context.Context, msg notify.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, msg)
	return nil
}

func (f *fakeNotifier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

func signStripePayload(ts int64, payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("."))
	mac.Write(payload)
	return "t=" + strconv.FormatInt(ts, 10) + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

func TestConfigValidationAndEnv(t *testing.T) {
	envMap := map[string]string{
		"HYDRO_DATABASE_DSN":          "data/test.db",
		"HYDRO_HTTP_PUBLIC_ORIGIN":    "https://shop.example.com",
		"HYDRO_SECURE_COOKIES":        "true",
		"HYDRO_STRIPE_SECRET_KEY":     "sk_live_abc123",
		"HYDRO_STRIPE_WEBHOOK_SECRET": "whsec_xyz789",
		"HYDRO_STRIPE_SUCCESS_URL":    "https://shop.example.com/checkout/success",
		"HYDRO_STRIPE_CANCEL_URL":     "https://shop.example.com/checkout/cancel",
	}
	lookup := func(k string) (string, bool) {
		val, found := envMap[k]
		return val, found
	}

	cfg, err := config.Load("", lookup, config.Overrides{})
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	sc := FromConfig(cfg)
	if !sc.Enabled() || sc.SecretKey != "sk_live_abc123" {
		t.Fatalf("unexpected Stripe config from Load: %+v", sc)
	}
	if issues := config.ExtensionProductionIssues(cfg, lookup); len(issues) != 0 {
		t.Fatalf("expected zero production issues, got %v", issues)
	}

	// Missing webhook secret should fail validation when secret_key is set.
	bad := &Config{SecretKey: "sk_test_123", SuccessURL: "https://shop.example.com/ok", CancelURL: "https://shop.example.com/cancel"}
	if err := validateExtension(config.Config{}, bad); err == nil {
		t.Fatal("expected validateExtension error when webhook_secret is missing")
	}

	// Placeholder secret should trigger productionIssues.
	insecure := &Config{SecretKey: "CHANGE_ME", WebhookSecret: "CHANGE_ME", SuccessURL: "https://example.com/ok", CancelURL: "https://example.com/cancel"}
	if issues := productionIssues(config.Config{}, func(string) (string, bool) { return "", false }, insecure); len(issues) < 2 {
		t.Fatalf("expected insecure secret issues, got %v", issues)
	}
}

func TestStartPaymentAndProratedLineItems(t *testing.T) {
	var receivedAuth string
	var receivedIdem string
	var receivedForm url.Values

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/checkout/sessions" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		receivedAuth = r.Header.Get("Authorization")
		receivedIdem = r.Header.Get("Idempotency-Key")
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		receivedForm = r.PostForm
		_ = json.NewEncoder(w).Encode(CheckoutSession{
			ID:  "cs_test_session_1",
			URL: "https://checkout.stripe.com/c/pay/cs_test_session_1",
		})
	}))
	defer srv.Close()

	now := time.Unix(1733340000, 0).UTC()
	p := Provider{
		Config: Config{
			SecretKey:  "sk_test_123",
			SuccessURL: "https://shop.example.com/thanks",
			CancelURL:  "https://shop.example.com/cart",
			APIBaseURL: srv.URL,
		},
		Now: func() time.Time { return now },
	}

	// Order with shipping + promo discount so TotalCents differs from raw sum(items).
	order := commerce.Order{
		ID:            "ord_99",
		OrderNumber:   "HG-10099",
		GuestEmail:    "ada@example.com",
		Currency:      "USD",
		SubtotalCents: 3000,
		DiscountCents: 500,
		ShippingCents: 500,
		TotalCents:    3000,
	}
	items := []commerce.OrderItem{
		{Title: "Black Belt", SKU: "BELT-BLK", Quantity: 1, TotalCents: 2000},
		{Title: "Brass Buckle", SKU: "BCK-BRS", Quantity: 1, TotalCents: 1000},
	}

	start, err := p.StartPayment(context.Background(), order, items)
	if err != nil {
		t.Fatalf("StartPayment failed: %v", err)
	}
	if start.Token != "cs_test_session_1" || start.ProviderRef != "cs_test_session_1" || start.Method != "stripe" {
		t.Fatalf("unexpected PaymentStart: %+v", start)
	}
	if receivedAuth != "Bearer sk_test_123" {
		t.Fatalf("Authorization = %q, want Bearer sk_test_123", receivedAuth)
	}
	if !strings.HasPrefix(receivedIdem, "hydro-cs-ord_99-") || len(receivedIdem) <= len("hydro-cs-ord_99-") {
		t.Fatalf("Idempotency-Key = %q, want hydro-cs-ord_99-<random>", receivedIdem)
	}
	// A retry attempt on the same order must use a fresh Idempotency-Key.
	firstKey := receivedIdem
	if _, err := p.StartPayment(context.Background(), order, items); err != nil {
		t.Fatalf("retry StartPayment failed: %v", err)
	}
	if receivedIdem == firstKey {
		t.Fatalf("retry StartPayment reused Idempotency-Key %q", firstKey)
	}
	if got := receivedForm.Get("metadata[order_id]"); got != "ord_99" {
		t.Fatalf("metadata[order_id] = %q, want ord_99", got)
	}
	if !strings.Contains(receivedForm.Get("success_url"), "session_id={CHECKOUT_SESSION_ID}") {
		t.Fatalf("expected session placeholder in success_url: %q", receivedForm.Get("success_url"))
	}

	// Sum of line_items[*][price_data][unit_amount] must match order.TotalCents exactly.
	var totalSent int64
	for i := 0; ; i++ {
		amtStr := receivedForm.Get("line_items[" + strconv.Itoa(i) + "][price_data][unit_amount]")
		if amtStr == "" {
			break
		}
		amt, _ := strconv.ParseInt(amtStr, 10, 64)
		totalSent += amt
	}
	if totalSent != order.TotalCents {
		t.Fatalf("sum of Stripe line items = %d, want %d", totalSent, order.TotalCents)
	}
}

func TestVerifySignatureAndKeyRotation(t *testing.T) {
	now := time.Unix(1733340000, 0)
	payload := []byte(`{"id":"evt_1","type":"checkout.session.completed"}`)
	secret := "whsec_secret"

	validSig := signStripePayload(now.Unix(), payload, secret)
	if err := VerifySignature(payload, validSig, secret, now, 300*time.Second); err != nil {
		t.Fatalf("expected valid signature to pass: %v", err)
	}

	// Key rotation produces multiple v1 entries; either matching should pass.
	rotatedSig := "t=" + strconv.FormatInt(now.Unix(), 10) + ",v1=deadbeef,v1=" + strings.TrimPrefix(strings.Split(validSig, ",")[1], "v1=")
	if err := VerifySignature(payload, rotatedSig, secret, now, 300*time.Second); err != nil {
		t.Fatalf("expected rotated multi-v1 signature to pass: %v", err)
	}

	// Wrong signature must fail.
	if err := VerifySignature(payload, "t="+strconv.FormatInt(now.Unix(), 10)+",v1=0000", secret, now, 300*time.Second); err == nil {
		t.Fatal("expected tampered signature to fail")
	}

	// Replay outside tolerance must fail.
	oldSig := signStripePayload(now.Add(-10*time.Minute).Unix(), payload, secret)
	if err := VerifySignature(payload, oldSig, secret, now, 5*time.Minute); err == nil {
		t.Fatal("expected expired signature timestamp to fail")
	}
}

func TestWebhookIdempotentAndCurrencyMismatchAlert(t *testing.T) {
	now := time.Unix(1733340000, 0).UTC()
	secret := "whsec_test_123"
	svc := newFakeConfirmer()
	svc.orders["ord_1"] = commerce.Order{ID: "ord_1", Currency: "USD", TotalCents: 2500, PaymentStatus: commerce.PaymentPending}
	svc.orders["ord_mismatch"] = commerce.Order{ID: "ord_mismatch", Currency: "EUR", TotalCents: 2500, PaymentStatus: commerce.PaymentPending}
	notifier := &fakeNotifier{}

	h := Handler{
		Service:  svc,
		Provider: Provider{Config: Config{WebhookSecret: secret, WebhookToleranceSeconds: 300}, Now: func() time.Time { return now }},
		Notifier: notifier,
	}

	sendEvent := func(session CheckoutSession) *httptest.ResponseRecorder {
		obj, _ := json.Marshal(session)
		ev := map[string]any{
			"id":   "evt_1",
			"type": "checkout.session.completed",
			"data": map[string]any{"object": json.RawMessage(obj)},
		}
		raw, _ := json.Marshal(ev)
		req := httptest.NewRequest(http.MethodPost, WebhookPath, bytes.NewReader(raw))
		req.Header.Set("Stripe-Signature", signStripePayload(now.Unix(), raw, secret))
		rr := httptest.NewRecorder()
		h.webhook(rr, req)
		return rr
	}

	// First paid webhook settles the order.
	res1 := sendEvent(CheckoutSession{
		ID:            "cs_1",
		PaymentStatus: "paid",
		PaymentIntent: "pi_1",
		AmountTotal:   2500,
		Currency:      "usd",
		Metadata:      map[string]string{"order_id": "ord_1"},
	})
	if res1.Code != http.StatusOK {
		t.Fatalf("webhook 1 status = %d, want 200", res1.Code)
	}
	if len(svc.confirmed) != 1 || svc.confirmed[0].ProviderPaymentID != "pi_1" {
		t.Fatalf("expected 1 confirmation with pi_1, got %+v", svc.confirmed)
	}

	// Duplicate webhook is a clean 200 OK no-op.
	res2 := sendEvent(CheckoutSession{
		ID:            "cs_1",
		PaymentStatus: "paid",
		PaymentIntent: "pi_1",
		AmountTotal:   2500,
		Currency:      "usd",
		Metadata:      map[string]string{"order_id": "ord_1"},
	})
	if res2.Code != http.StatusOK || len(svc.confirmed) != 1 {
		t.Fatalf("duplicate webhook should be 200 OK no-op; status=%d confirmed=%d", res2.Code, len(svc.confirmed))
	}

	// Bad signature returns 400.
	badReq := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(`{}`))
	badReq.Header.Set("Stripe-Signature", "t=1,v1=invalid")
	badRR := httptest.NewRecorder()
	h.webhook(badRR, badReq)
	if badRR.Code != http.StatusBadRequest {
		t.Fatalf("invalid signature status = %d, want 400", badRR.Code)
	}

	// Currency mismatch must trigger refund_required + operator alert.
	misRes := sendEvent(CheckoutSession{
		ID:            "cs_bad_cur",
		PaymentStatus: "paid",
		PaymentIntent: "pi_bad_cur",
		AmountTotal:   2500,
		Currency:      "usd",
		Metadata:      map[string]string{"order_id": "ord_mismatch"},
	})
	if misRes.Code != http.StatusOK {
		t.Fatalf("mismatch webhook status = %d, want 200", misRes.Code)
	}
	commercetransport.WaitNotifications()
	// 1st message was "New order (paid)" from res1; 2nd is the currency mismatch alert.
	if len(svc.refundRequired) != 1 || notifier.count() != 2 {
		t.Fatalf("expected refund_required and operator alert, got refunds=%d alerts=%d", len(svc.refundRequired), notifier.count())
	}

	// Late payment error must return HTTP 200 (terminal) while logging refund_required + operator alert.
	svc.confirmErr = commerce.ErrLatePayment
	lateRes := sendEvent(CheckoutSession{
		ID:            "cs_late",
		PaymentStatus: "paid",
		PaymentIntent: "pi_late",
		AmountTotal:   2500,
		Currency:      "usd",
		Metadata:      map[string]string{"order_id": "ord_1"},
	})
	if lateRes.Code != http.StatusOK {
		t.Fatalf("late payment webhook status = %d, want 200", lateRes.Code)
	}
	if len(svc.refundRequired) != 2 || notifier.count() != 3 {
		t.Fatalf("expected late payment refund_required + alert, got refunds=%d alerts=%d", len(svc.refundRequired), notifier.count())
	}
}

func TestRefundAndCheckPendingRecovery(t *testing.T) {
	var refundForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			_ = r.ParseForm()
			refundForm = r.PostForm
			_ = json.NewEncoder(w).Encode(RefundResult{ID: "re_1", Status: "succeeded", Amount: 4200})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/checkout/sessions/cs_lost_webhook":
			_ = json.NewEncoder(w).Encode(CheckoutSession{
				ID:                "cs_lost_webhook",
				PaymentStatus:     "paid",
				PaymentIntent:     "pi_recovered",
				ClientReferenceID: "ord_lost",
				AmountTotal:       4200,
				Currency:          "eur",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := Provider{Config: Config{SecretKey: "sk_test_123", APIBaseURL: srv.URL}}
	err := p.Refund(context.Background(), commerce.Order{ID: "ord_1", TotalCents: 4200}, commerce.PaymentCharge{
		ID:                "chg_1",
		Provider:          "stripe",
		ProviderPaymentID: "pi_123",
		AmountCents:       4200,
	})
	if err != nil {
		t.Fatalf("Refund failed: %v", err)
	}
	if refundForm.Get("payment_intent") != "pi_123" || refundForm.Get("amount") != "4200" {
		t.Fatalf("unexpected refund params: %v", refundForm)
	}

	svc := newFakeConfirmer()
	svc.orders["ord_lost"] = commerce.Order{
		ID:            "ord_lost",
		Currency:      "EUR",
		TotalCents:    4200,
		PaymentStatus: commerce.PaymentPending,
		PaymentRef:    "cs_lost_webhook",
	}
	h := Handler{Service: svc, Provider: p}
	h.CheckPending(context.Background(), []commerce.Order{svc.orders["ord_lost"]})
	if len(svc.confirmed) != 1 || svc.confirmed[0].OrderID != "ord_lost" || svc.confirmed[0].ProviderPaymentID != "pi_recovered" {
		t.Fatalf("expected CheckPending to settle ord_lost, got %+v", svc.confirmed)
	}
}
