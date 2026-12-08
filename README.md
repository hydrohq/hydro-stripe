# HydroGo Stripe Module (`hydro-stripe`)

Official open-source **Stripe** payment gateway overlay for [HydroGo](https://github.com/hydrohq/hydrogo) — zero third-party SDK dependencies, stdlib `net/http` client, Checkout Sessions, HMAC-SHA256 webhook verification with key-rotation support, idempotent order settlement, refunds, and automatic lost-webhook reconciliation.

---

## Quick Start

> **Requirements:** HydroGo `>= v0.7.5` (or `main`) and Go `1.27+` (or `GOTOOLCHAIN=auto`).

1. **Apply onto a HydroGo checkout and build:**

```bash
git clone https://github.com/hydrohq/hydrogo.git
git clone https://github.com/hydrohq/hydro-stripe.git

bash hydro-stripe/apply.sh ./hydrogo --build
```

*(If you also use `hydrohq/hydro-modules`, apply both overlays and build with `-tags hydromodules,hydrostripe`.)*

2. **Configure `config.yaml` (or environment variables):**

```yaml
modules:
  commerce: true

stripe:
  secret_key: ""        # Prefer HYDRO_STRIPE_SECRET_KEY in env / systemd EnvironmentFile
  webhook_secret: ""    # Prefer HYDRO_STRIPE_WEBHOOK_SECRET
  success_url: "https://yourstore.com/checkout/success"
  cancel_url: "https://yourstore.com/checkout/cancel"
```

Supported environment variables:
- `HYDRO_STRIPE_SECRET_KEY` (`sk_live_...` or `sk_test_...`)
- `HYDRO_STRIPE_WEBHOOK_SECRET` (`whsec_...`)
- `HYDRO_STRIPE_SUCCESS_URL`
- `HYDRO_STRIPE_CANCEL_URL`
- `HYDRO_STRIPE_API_BASE_URL` (optional, defaults to `https://api.stripe.com`)

3. **Register webhook in Stripe Dashboard (or test locally with Stripe CLI):**

- Endpoint URL: `POST https://yourstore.com/api/v1/payments/stripe/webhook`
- Events to listen for:
  - `checkout.session.completed`
  - `checkout.session.async_payment_succeeded`
  - `checkout.session.async_payment_failed`
  - `checkout.session.expired`
  - `customer.subscription.created` / `updated` / `deleted` *(SaaS subscriptions)*
  - `invoice.paid` / `invoice.payment_failed` *(recurring billing)*

### SaaS Subscriptions & Customer Portal Endpoints

- `POST /api/v1/payments/stripe/subscriptions/checkout` *(protected)* — creates a `mode=subscription` Checkout Session from `price_id`, optional `trial_period_days`, `customer_email` / `customer_id`.
- `POST /api/v1/payments/stripe/billing-portal` *(protected)* — creates a self-serve Stripe Billing Portal URL from `customer_id`.

Local testing with Stripe CLI:

```bash
stripe listen --forward-to http://127.0.0.1:8080/api/v1/payments/stripe/webhook
```

---

## Verify It Works (Testing & Production Checklist)

1. **Automated Unit + Full SQLite End-to-End Suite:**

```bash
bash hydro-stripe/apply.sh ./hydrogo
cd ./hydrogo
go test -v -tags hydrostripe ./modules/payments/stripe/... ./cmd/hydro/...
```

The included `TestStripeFullStackSQLiteLifecycle` runs an end-to-end SQLite checkout → payment retry → HMAC-SHA256 webhook → idempotency → admin refund → lost-webhook `CheckPending` recovery suite.

2. **Check Active Payment Methods Route:**

```bash
curl -s http://127.0.0.1:8080/api/v1/commerce/checkout-config
# payment_methods must include "stripe"
```

3. **Production Health & Reconciliation Checks:**

```bash
hydro doctor --config config.yaml
hydro commerce reconcile --hold 30m --stale-after 15m --limit 100 --json
```

---

## Architecture Highlights

- **Zero external dependencies:** Direct Stripe REST API v1 client over `net/http` with strict 1 MiB response limits and 15s timeouts.
- **Exact total matching:** Proportionally allocates shipping, tax, and promo code discounts across Checkout Session line items so `amount_total` always equals `order.TotalCents`.
- **Constant-time HMAC-SHA256 verification:** Validates `Stripe-Signature` (`t=<ts>,v1=<hex>`) across all `v1` signatures (supporting key rotation) within a 300s replay tolerance window.
- **Idempotent settlement + Lost-Webhook Watchdog:** Implements both `commerce.PaymentRefunder` (`POST /v1/refunds`) and `commerce.PendingPaymentChecker` (`GET /v1/checkout/sessions/{id}`) so closed browser tabs or dropped webhooks still settle cleanly.

## License

MIT License — see [LICENSE](./LICENSE).
