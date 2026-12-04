//go:build hydrostripe

package main

import (
	"time"

	"github.com/hydrohq/hydrogo/internal/config"
	"github.com/hydrohq/hydrogo/internal/notify"
	"github.com/hydrohq/hydrogo/internal/server"
	"github.com/hydrohq/hydrogo/modules/commerce"
	commercetransport "github.com/hydrohq/hydrogo/modules/commerce/transport"
	"github.com/hydrohq/hydrogo/modules/payments/stripe"
)

func init() {
	server.AllowDuringMaintenance(stripe.WebhookPath)

	registerPaymentAddon(paymentAddon{
		Name: "stripe",
		Enabled: func(modules map[string]bool, cfg config.Config) bool {
			return modules["commerce"] && stripe.FromConfig(cfg).Enabled()
		},
		CSRFExemptPaths: func(modules map[string]bool, cfg config.Config) []string {
			if !modules["commerce"] || !stripe.FromConfig(cfg).Enabled() {
				return nil
			}
			return []string{stripe.WebhookPath}
		},
		Build: func(a *serveApp, svc commerce.Service, notifier notify.Sender) (commerce.PaymentProvider, commerce.PendingPaymentChecker, []commercetransport.Route) {
			cfg := stripe.FromConfig(a.cfg)
			prov := stripe.Provider{Config: cfg}
			handler := stripe.Handler{
				Service:  svc,
				Provider: prov,
				Logger:   a.logger,
				Notifier: notifier,
				Limiter:  a.newRateLimiter(600, time.Minute),
			}
			return prov, handler, handler.Routes()
		},
	})
}
