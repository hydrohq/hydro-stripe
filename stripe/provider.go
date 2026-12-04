package stripe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hydrohq/hydrogo/modules/commerce"
)

// Provider implements commerce.PaymentProvider and commerce.PaymentRefunder for Stripe.
type Provider struct {
	Config Config
	Client *Client
	Now    func() time.Time
}

// Names advertises "stripe" so GET /api/v1/commerce/checkout-config lists it.
func (p Provider) Names() []string {
	return []string{"stripe"}
}

func (p Provider) client() *Client {
	if p.Client != nil {
		return p.Client
	}
	return NewClient(p.Config)
}

func (p Provider) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// StartPayment creates a hosted Stripe Checkout Session for the order and
// returns its redirect URL plus the Checkout Session ID as ProviderRef so
// lost-webhook reconciliation can query the session later.
func (p Provider) StartPayment(ctx context.Context, order commerce.Order, items []commerce.OrderItem) (commerce.PaymentStart, error) {
	if !p.Config.Enabled() {
		return commerce.PaymentStart{}, errors.New("stripe: secret_key is not configured")
	}
	if order.ID == "" {
		return commerce.PaymentStart{}, errors.New("stripe: order id is required")
	}
	if order.TotalCents <= 0 {
		return commerce.PaymentStart{}, errors.New("stripe: order total must be positive")
	}

	currency := normalizeStripeCurrency(order.Currency)
	lineItems := buildCheckoutLineItems(order, items, currency)

	// Stripe requires expires_at >= 30 minutes from creation; align with HydroGo's stock hold window.
	expiresAt := p.now().Add(31 * time.Minute)
	if !order.HoldUntil.IsZero() && order.HoldUntil.After(expiresAt) {
		expiresAt = order.HoldUntil.UTC()
	}

	params := CreateCheckoutSessionParams{
		OrderID:           order.ID,
		ClientReferenceID: order.ID,
		CustomerEmail:     strings.TrimSpace(order.GuestEmail),
		SuccessURL:        withSessionPlaceholder(withOrderQuery(p.Config.SuccessURL, order.ID)),
		CancelURL:         withOrderQuery(p.Config.CancelURL, order.ID),
		ExpiresAt:         expiresAt,
		LineItems:         lineItems,
	}

	// Checkout Session creation uses a per-attempt idempotency key so shoppers
	// retrying via POST /api/v1/commerce/orders/{id}/payment after canceling or
	// letting a session expire do not hit Stripe's parameter-mismatch check as
	// expires_at advances.
	idempotencyKey := "hydro-cs-" + order.ID + "-" + randomHex(8)
	session, err := p.client().CreateCheckoutSession(ctx, params, idempotencyKey)
	if err != nil {
		return commerce.PaymentStart{}, err
	}
	if strings.TrimSpace(session.ID) == "" || strings.TrimSpace(session.URL) == "" {
		return commerce.PaymentStart{}, errors.New("stripe: checkout session response missing id or url")
	}

	return commerce.PaymentStart{
		Token:       session.ID,
		RedirectURL: session.URL,
		Method:      "stripe",
		ProviderRef: session.ID,
	}, nil
}

// Refund returns the paid charge through Stripe Refunds API.
func (p Provider) Refund(ctx context.Context, order commerce.Order, charge commerce.PaymentCharge) error {
	if !p.Config.Enabled() {
		return errors.New("stripe: secret_key is not configured")
	}
	if strings.TrimSpace(charge.ProviderPaymentID) == "" {
		return errors.New("stripe: missing provider payment_intent id for refund")
	}
	amount := charge.AmountCents
	if amount <= 0 {
		amount = order.TotalCents
	}
	idempotencyKey := fmt.Sprintf("hydro-refund-%s-%s", order.ID, firstNonEmpty(charge.ID, charge.ProviderPaymentID))
	res, err := p.client().CreateRefund(ctx, charge.ProviderPaymentID, amount, idempotencyKey)
	if err != nil {
		return err
	}
	if res.Status == "failed" || res.Status == "canceled" {
		return fmt.Errorf("stripe: refund %s ended in status %q", res.ID, res.Status)
	}
	return nil
}

func normalizeStripeCurrency(raw string) string {
	c := strings.ToLower(strings.TrimSpace(raw))
	switch c {
	case "", "tl":
		return "try"
	default:
		return c
	}
}

// buildCheckoutLineItems builds Stripe Checkout line items whose exact sum equals order.TotalCents.
// Whenever shipping, taxes, or order-level discounts make order.TotalCents differ from sum(item totals),
// we keep a quantity=1 consolidated order breakdown or per-item adjusted unit totals so Stripe never rejects
// or charges a mismatched amount.
func buildCheckoutLineItems(order commerce.Order, items []commerce.OrderItem, currency string) []CheckoutLineItem {
	// Fast clean representation: if discounts/tax/shipping are present OR items contain fractional remainder,
	// build an exact line-item list when quantities divide cleanly, or fall back to one line per SKU if exact.
	type candidate struct {
		title  string
		amount int64
	}
	var lines []candidate
	for _, it := range items {
		if it.TotalCents <= 0 {
			continue
		}
		name := strings.TrimSpace(it.Title)
		if name == "" {
			name = strings.TrimSpace(it.SKU)
		}
		if name == "" {
			name = "Order Item"
		}
		lines = append(lines, candidate{title: name, amount: it.TotalCents})
	}

	if order.ShippingCents > 0 {
		lines = append(lines, candidate{title: "Shipping", amount: order.ShippingCents})
	}

	var sum int64
	for _, l := range lines {
		sum += l.amount
	}

	// If sum already matches TotalCents and every line is positive, pass itemized breakdown (qty=1 with total unit price).
	if len(lines) > 0 && sum == order.TotalCents {
		out := make([]CheckoutLineItem, 0, len(lines))
		for _, l := range lines {
			out = append(out, CheckoutLineItem{
				Name:       l.title,
				Quantity:   1,
				UnitAmount: l.amount,
				Currency:   currency,
			})
		}
		return out
	}

	// Proportionally allocate TotalCents across item lines (excluding shipping if items cover everything),
	// or fall back to a single summary line equal to TotalCents.
	if len(items) > 0 && sum > 0 {
		itemLines := make([]candidate, 0, len(items))
		var itemSum int64
		for _, it := range items {
			if it.TotalCents > 0 {
				itemLines = append(itemLines, candidate{
					title:  firstNonEmpty(strings.TrimSpace(it.Title), strings.TrimSpace(it.SKU), "Item"),
					amount: it.TotalCents,
				})
				itemSum += it.TotalCents
			}
		}
		if itemSum > 0 && len(itemLines) > 0 {
			var allocated int64
			largestIdx := 0
			var largestOrig int64
			for i := range itemLines {
				orig := itemLines[i].amount
				if orig > largestOrig {
					largestOrig = orig
					largestIdx = i
				}
				itemLines[i].amount = orig * order.TotalCents / itemSum
				allocated += itemLines[i].amount
			}
			itemLines[largestIdx].amount += order.TotalCents - allocated

			allPositive := true
			for _, l := range itemLines {
				if l.amount <= 0 {
					allPositive = false
					break
				}
			}
			if allPositive {
				out := make([]CheckoutLineItem, 0, len(itemLines))
				for _, l := range itemLines {
					out = append(out, CheckoutLineItem{
						Name:       l.title,
						Quantity:   1,
						UnitAmount: l.amount,
						Currency:   currency,
					})
				}
				return out
			}
		}
	}

	label := "Order " + firstNonEmpty(order.OrderNumber, order.ID)
	return []CheckoutLineItem{{
		Name:       label,
		Quantity:   1,
		UnitAmount: order.TotalCents,
		Currency:   currency,
	}}
}

func withOrderQuery(raw, orderID string) string {
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}
	return raw + sep + "order_id=" + orderID
}

func withSessionPlaceholder(raw string) string {
	if strings.Contains(raw, "{CHECKOUT_SESSION_ID}") {
		return raw
	}
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}
	return raw + sep + "session_id={CHECKOUT_SESSION_ID}"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
