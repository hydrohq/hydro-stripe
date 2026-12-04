package stripe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hydrohq/hydrogo/internal/database"
	"github.com/hydrohq/hydrogo/migrations"
	"github.com/hydrohq/hydrogo/modules/commerce"
	"github.com/hydrohq/hydrogo/modules/commerce/repository/sqlstore"
	commercetransport "github.com/hydrohq/hydrogo/modules/commerce/transport"
)

func TestStripeFullStackSQLiteLifecycle(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(ctx, database.SQLite, filepath.Join(t.TempDir(), "stripe-e2e.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := database.ApplyMigrations(ctx, db, database.SQLite, migrations.FS); err != nil {
		t.Fatalf("ApplyMigrations failed: %v", err)
	}

	var mu sync.Mutex
	sessionSeq := 0
	var createdSessions []string
	var refundedPIs []string
	paidSessions := map[string]CheckoutSession{}

	stripeMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			_ = r.ParseForm()
			sessionSeq++
			id := fmt.Sprintf("cs_test_%d", sessionSeq)
			createdSessions = append(createdSessions, r.Header.Get("Idempotency-Key"))
			sess := CheckoutSession{
				ID:                id,
				URL:               "https://checkout.stripe.com/pay/" + id,
				ClientReferenceID: r.PostForm.Get("client_reference_id"),
				PaymentStatus:     "unpaid",
				AmountTotal:       3000,
				Currency:          "usd",
				Metadata:          map[string]string{"order_id": r.PostForm.Get("metadata[order_id]")},
			}
			paidSessions[id] = sess
			_ = json.NewEncoder(w).Encode(sess)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/checkout/sessions/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/")
			sess, ok := paidSessions[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(sess)

		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			_ = r.ParseForm()
			pi := r.PostForm.Get("payment_intent")
			refundedPIs = append(refundedPIs, pi)
			_ = json.NewEncoder(w).Encode(RefundResult{
				ID:            "re_e2e_1",
				Status:        "succeeded",
				PaymentIntent: pi,
				Amount:        3000,
				Currency:      "usd",
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer stripeMock.Close()

	webhookSecret := "whsec_e2e_secret"
	stripeProvider := Provider{
		Config: Config{
			SecretKey:               "sk_test_e2e",
			WebhookSecret:           webhookSecret,
			SuccessURL:              "https://shop.example.com/thanks",
			CancelURL:               "https://shop.example.com/cart",
			APIBaseURL:              stripeMock.URL,
			WebhookToleranceSeconds: 300,
		},
	}

	store := sqlstore.Store{Dialect: database.SQLite}
	svc := commerce.Service{
		Transactions: database.NewTransactor(db),
		Repository:   store,
		Prices:       commerce.StaticPrices{"var_1": {Cents: 1500, Currency: "USD"}},
	}

	if _, err := svc.SetStock(ctx, "var_1", 5); err != nil {
		t.Fatalf("SetStock failed: %v", err)
	}

	stripeHandler := Handler{Service: svc, Provider: stripeProvider}
	notifier := &fakeNotifier{}
	stripeHandler.Notifier = notifier

	commerceHandler := commercetransport.Handler{
		Service:         svc,
		DefaultCurrency: "USD",
		PaymentProvider: stripeProvider,
		Refunder:        stripeProvider,
		PendingTracker:  commercetransport.NewPendingOrderTracker(),
		Notifier:        notifier,
	}

	mux := http.NewServeMux()
	for _, rt := range append(commerceHandler.Routes(), stripeHandler.Routes()...) {
		mux.Handle(rt.Pattern, rt.Handler)
	}

	// Helper to preserve cart session cookie cleanly across requests.
	var cartCookie *http.Cookie
	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if cartCookie != nil {
			req.AddCookie(cartCookie)
		}
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		for _, c := range rr.Result().Cookies() {
			if c.Name == "hydro_commerce_cart" {
				cartCookie = c
			}
		}
		return rr
	}

	// 1. Verify GET /api/v1/commerce/checkout-config advertises "stripe".
	cfgRes := doReq(http.MethodGet, "/api/v1/commerce/checkout-config", nil)
	if cfgRes.Code != http.StatusOK {
		t.Fatalf("checkout-config status = %d (%s)", cfgRes.Code, cfgRes.Body.String())
	}
	var cfgEnv struct {
		Data struct {
			PaymentMethods []string `json:"payment_methods"`
		} `json:"data"`
	}
	_ = json.Unmarshal(cfgRes.Body.Bytes(), &cfgEnv)
	if len(cfgEnv.Data.PaymentMethods) != 1 || cfgEnv.Data.PaymentMethods[0] != "stripe" {
		t.Fatalf("checkout-config payment_methods = %v, want [stripe]", cfgEnv.Data.PaymentMethods)
	}

	// 2. Add 2x var_1 ($30.00) to cart.
	addRes := doReq(http.MethodPost, "/api/v1/commerce/cart/items", map[string]any{
		"variant_id": "var_1",
		"quantity":   2,
	})
	if addRes.Code != http.StatusOK && addRes.Code != http.StatusCreated {
		t.Fatalf("add item status = %d (%s)", addRes.Code, addRes.Body.String())
	}

	// 3. Checkout with payment_method = stripe -> creates Order + Checkout Session + holds 2 units.
	ckRes := doReq(http.MethodPost, "/api/v1/commerce/checkout", map[string]any{
		"guest_name":      "Ada Lovelace",
		"guest_email":     "ada@example.com",
		"payment_method":  "stripe",
		"idempotency_key": "ck-e2e-1",
	})
	if ckRes.Code != http.StatusCreated {
		t.Fatalf("checkout status = %d (%s)", ckRes.Code, ckRes.Body.String())
	}
	var ckEnv struct {
		Data struct {
			ID            string                 `json:"id"`
			TotalCents    int64                  `json:"total_cents"`
			PaymentStatus commerce.PaymentStatus `json:"payment_status"`
			Payment       *commerce.PaymentStart `json:"payment"`
		} `json:"data"`
	}
	_ = json.Unmarshal(ckRes.Body.Bytes(), &ckEnv)
	orderID := ckEnv.Data.ID
	if orderID == "" || ckEnv.Data.Payment == nil || ckEnv.Data.Payment.Token != "cs_test_1" {
		t.Fatalf("unexpected checkout response: %s", ckRes.Body.String())
	}
	if ckEnv.Data.TotalCents != 3000 || ckEnv.Data.PaymentStatus != commerce.PaymentPending {
		t.Fatalf("unexpected order state: total=%d status=%s", ckEnv.Data.TotalCents, ckEnv.Data.PaymentStatus)
	}

	stock, _ := svc.Stock(ctx, "var_1")
	if stock.Available != 3 || stock.Reserved != 2 {
		t.Fatalf("stock after checkout = available:%d reserved:%d, want 3/2", stock.Available, stock.Reserved)
	}

	// 4. Retry payment via POST /orders/{id}/payment -> gets fresh Checkout Session & fresh Idempotency-Key.
	retryRes := doReq(http.MethodPost, "/api/v1/commerce/orders/"+orderID+"/payment", map[string]any{
		"payment_method": "stripe",
	})
	if retryRes.Code != http.StatusOK {
		t.Fatalf("retry payment status = %d (%s)", retryRes.Code, retryRes.Body.String())
	}
	if len(createdSessions) != 2 || createdSessions[0] == createdSessions[1] {
		t.Fatalf("expected 2 distinct Idempotency-Keys on retry, got %v", createdSessions)
	}

	// 5. Deliver signed Stripe webhook -> settles order to paid, clears reservation.
	evBody, _ := json.Marshal(map[string]any{
		"id":   "evt_e2e_1",
		"type": "checkout.session.completed",
		"data": map[string]any{
			"object": CheckoutSession{
				ID:            "cs_test_2",
				PaymentStatus: "paid",
				PaymentIntent: "pi_e2e_1",
				AmountTotal:   3000,
				Currency:      "usd",
				Metadata:      map[string]string{"order_id": orderID},
			},
		},
	})
	sendSignedWebhook := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, WebhookPath, bytes.NewReader(evBody))
		req.Header.Set("Stripe-Signature", signStripePayload(time.Now().Unix(), evBody, webhookSecret))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}
	if wh1 := sendSignedWebhook(); wh1.Code != http.StatusOK {
		t.Fatalf("webhook 1 status = %d (%s)", wh1.Code, wh1.Body.String())
	}
	// Duplicate webhook is an idempotent 200 OK no-op.
	if wh2 := sendSignedWebhook(); wh2.Code != http.StatusOK {
		t.Fatalf("webhook 2 status = %d (%s)", wh2.Code, wh2.Body.String())
	}
	commercetransport.WaitNotifications()

	paidOrder, err := svc.Order(ctx, orderID)
	if err != nil || paidOrder.PaymentStatus != commerce.PaymentPaid {
		t.Fatalf("order status = %s (err=%v), want paid", paidOrder.PaymentStatus, err)
	}
	stock, _ = svc.Stock(ctx, "var_1")
	if stock.Available != 3 || stock.Reserved != 0 {
		t.Fatalf("stock after webhook paid = available:%d reserved:%d, want 3/0", stock.Available, stock.Reserved)
	}

	// 6. Admin refund endpoint refunds Stripe PaymentIntent pi_e2e_1 and restores stock to 5.
	refRes := doReq(http.MethodPost, "/api/v1/admin/commerce/orders/"+orderID+"/refund", nil)
	if refRes.Code != http.StatusOK {
		t.Fatalf("admin refund status = %d (%s)", refRes.Code, refRes.Body.String())
	}
	if len(refundedPIs) != 1 || refundedPIs[0] != "pi_e2e_1" {
		t.Fatalf("refunded PIs = %v, want [pi_e2e_1]", refundedPIs)
	}
	refundedOrder, _ := svc.Order(ctx, orderID)
	if refundedOrder.PaymentStatus != commerce.PaymentRefunded {
		t.Fatalf("order after refund status = %s, want refunded", refundedOrder.PaymentStatus)
	}
	stock, _ = svc.Stock(ctx, "var_1")
	if stock.Available != 5 || stock.Reserved != 0 {
		t.Fatalf("stock after refund = available:%d reserved:%d, want 5/0", stock.Available, stock.Reserved)
	}

	// 7. Lost-webhook recovery via CheckPending on a second order whose webhook never arrived.
	cartCookie = nil
	_ = doReq(http.MethodPost, "/api/v1/commerce/cart/items", map[string]any{"variant_id": "var_1", "quantity": 1})
	ck2 := doReq(http.MethodPost, "/api/v1/commerce/checkout", map[string]any{
		"guest_email":     "grace@example.com",
		"payment_method":  "stripe",
		"idempotency_key": "ck-e2e-2",
	})
	var ck2Env struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(ck2.Body.Bytes(), &ck2Env)
	order2, _ := svc.Order(ctx, ck2Env.Data.ID)
	if order2.PaymentRef == "" {
		t.Fatalf("expected PaymentRef persisted on order2")
	}
	mu.Lock()
	sess2 := paidSessions[order2.PaymentRef]
	sess2.PaymentStatus = "paid"
	sess2.PaymentIntent = "pi_e2e_recovered"
	sess2.AmountTotal = order2.TotalCents
	paidSessions[order2.PaymentRef] = sess2
	mu.Unlock()

	stripeHandler.CheckPending(ctx, []commerce.Order{order2})
	commercetransport.WaitNotifications()

	recovered, _ := svc.Order(ctx, order2.ID)
	if recovered.PaymentStatus != commerce.PaymentPaid {
		t.Fatalf("CheckPending did not settle order2: status=%s", recovered.PaymentStatus)
	}
}
