package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxAPIResponseBytes = 1 << 20 // 1 MiB safety limit for Stripe responses
	defaultHTTPTimeout  = 15 * time.Second
)

// Client calls Stripe REST API v1 directly over net/http.
type Client struct {
	SecretKey  string
	BaseURL    string
	HTTPClient *http.Client
}

// NewClient creates a Stripe API client from Config.
func NewClient(cfg Config) *Client {
	return &Client{
		SecretKey:  strings.TrimSpace(cfg.SecretKey),
		BaseURL:    cfg.apiBaseURL(),
		HTTPClient: &http.Client{Timeout: defaultHTTPTimeout},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func (c *Client) baseURL() string {
	if u := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); u != "" {
		return u
	}
	return DefaultAPIBaseURL
}

// APIError represents an error payload returned by Stripe.
type APIError struct {
	StatusCode int
	Type       string `json:"type"`
	Code       string `json:"code"`
	Message    string `json:"message"`
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("stripe api (%d %s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Type != "" {
		return fmt.Sprintf("stripe api (%d %s): %s", e.StatusCode, e.Type, e.Message)
	}
	return fmt.Sprintf("stripe api (%d): %s", e.StatusCode, e.Message)
}

type apiErrorEnvelope struct {
	Error struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// CheckoutLineItem describes one line item in a Checkout Session.
type CheckoutLineItem struct {
	Name       string
	Quantity   int
	UnitAmount int64
	Currency   string
}

// CreateCheckoutSessionParams configures a one-time payment Checkout Session.
type CreateCheckoutSessionParams struct {
	OrderID           string
	ClientReferenceID string
	CustomerEmail     string
	SuccessURL        string
	CancelURL         string
	ExpiresAt         time.Time
	LineItems         []CheckoutLineItem
}

// CheckoutSession represents the Stripe Checkout Session fields HydroGo uses.
type CheckoutSession struct {
	ID                string            `json:"id"`
	URL               string            `json:"url"`
	Status            string            `json:"status"`
	PaymentStatus     string            `json:"payment_status"`
	PaymentIntent     string            `json:"payment_intent"`
	ClientReferenceID string            `json:"client_reference_id"`
	AmountTotal       int64             `json:"amount_total"`
	Currency          string            `json:"currency"`
	Metadata          map[string]string `json:"metadata"`
}

// RefundResult represents the Stripe Refund fields HydroGo inspects.
type RefundResult struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	PaymentIntent string `json:"payment_intent"`
}

// CreateCheckoutSession creates a Checkout Session on Stripe with idempotency protection.
func (c *Client) CreateCheckoutSession(ctx context.Context, params CreateCheckoutSessionParams, idempotencyKey string) (CheckoutSession, error) {
	form := url.Values{}
	form.Set("mode", "payment")
	form.Set("success_url", params.SuccessURL)
	form.Set("cancel_url", params.CancelURL)
	if params.ClientReferenceID != "" {
		form.Set("client_reference_id", params.ClientReferenceID)
	}
	if params.OrderID != "" {
		form.Set("metadata[order_id]", params.OrderID)
		form.Set("payment_intent_data[metadata][order_id]", params.OrderID)
	}
	if params.CustomerEmail != "" {
		form.Set("customer_email", params.CustomerEmail)
	}
	if !params.ExpiresAt.IsZero() {
		form.Set("expires_at", strconv.FormatInt(params.ExpiresAt.Unix(), 10))
	}

	for i, item := range params.LineItems {
		prefix := fmt.Sprintf("line_items[%d]", i)
		form.Set(prefix+"[price_data][currency]", strings.ToLower(item.Currency))
		form.Set(prefix+"[price_data][unit_amount]", strconv.FormatInt(item.UnitAmount, 10))
		form.Set(prefix+"[price_data][product_data][name]", item.Name)
		form.Set(prefix+"[quantity]", strconv.Itoa(item.Quantity))
	}

	var out CheckoutSession
	if err := c.doForm(ctx, http.MethodPost, "/v1/checkout/sessions", form, idempotencyKey, &out); err != nil {
		return CheckoutSession{}, err
	}
	return out, nil
}

// RetrieveCheckoutSession fetches the authoritative Checkout Session state from Stripe.
func (c *Client) RetrieveCheckoutSession(ctx context.Context, sessionID string) (CheckoutSession, error) {
	path := "/v1/checkout/sessions/" + url.PathEscape(strings.TrimSpace(sessionID))
	var out CheckoutSession
	if err := c.doForm(ctx, http.MethodGet, path, nil, "", &out); err != nil {
		return CheckoutSession{}, err
	}
	return out, nil
}

// CreateRefund issues a full or specified refund on a PaymentIntent.
func (c *Client) CreateRefund(ctx context.Context, paymentIntentID string, amountCents int64, idempotencyKey string) (RefundResult, error) {
	form := url.Values{}
	form.Set("payment_intent", strings.TrimSpace(paymentIntentID))
	if amountCents > 0 {
		form.Set("amount", strconv.FormatInt(amountCents, 10))
	}
	var out RefundResult
	if err := c.doForm(ctx, http.MethodPost, "/v1/refunds", form, idempotencyKey, &out); err != nil {
		return RefundResult{}, err
	}
	return out, nil
}

func (c *Client) doForm(ctx context.Context, method, path string, form url.Values, idempotencyKey string, dest any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL()+path, body)
	if err != nil {
		return fmt.Errorf("stripe: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.SecretKey)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if strings.TrimSpace(idempotencyKey) != "" {
		req.Header.Set("Idempotency-Key", strings.TrimSpace(idempotencyKey))
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("stripe: request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return fmt.Errorf("stripe: read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var env apiErrorEnvelope
		if json.Unmarshal(raw, &env) == nil && env.Error.Message != "" {
			return &APIError{
				StatusCode: resp.StatusCode,
				Type:       env.Error.Type,
				Code:       env.Error.Code,
				Message:    env.Error.Message,
			}
		}
		return &APIError{
			StatusCode: resp.StatusCode,
			Message:    strings.TrimSpace(string(raw)),
		}
	}

	if dest != nil {
		if err := json.Unmarshal(raw, dest); err != nil {
			return fmt.Errorf("stripe: decode response: %w", err)
		}
	}
	return nil
}
