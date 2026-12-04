// Package stripe implements HydroGo's commerce.PaymentProvider,
// commerce.PaymentRefunder, and commerce.PendingPaymentChecker using Stripe's
// REST API v1 and signed webhooks with zero third-party SDK dependencies.
package stripe

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/hydrohq/hydrogo/internal/config"
)

const (
	DefaultAPIBaseURL       = "https://api.stripe.com"
	DefaultWebhookTolerance = 300 // 5 minutes (matches Stripe official SDK default)
)

// Config holds Stripe Checkout + webhook settings from the `stripe:` section of config.yaml.
type Config struct {
	SecretKey               string `yaml:"secret_key"`
	WebhookSecret           string `yaml:"webhook_secret"`
	SuccessURL              string `yaml:"success_url"`
	CancelURL               string `yaml:"cancel_url"`
	APIBaseURL              string `yaml:"api_base_url"`
	WebhookToleranceSeconds int    `yaml:"webhook_tolerance_seconds"`
}

// Enabled reports whether Stripe is configured.
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.SecretKey) != ""
}

func (c Config) apiBaseURL() string {
	if u := strings.TrimRight(strings.TrimSpace(c.APIBaseURL), "/"); u != "" {
		return u
	}
	return DefaultAPIBaseURL
}

func (c Config) toleranceSeconds() int {
	if c.WebhookToleranceSeconds > 0 {
		return c.WebhookToleranceSeconds
	}
	return DefaultWebhookTolerance
}

func init() {
	config.RegisterExtension(config.Extension{
		Section:          "stripe",
		Defaults:         defaultConfig,
		Env:              applyEnv,
		Validate:         validateExtension,
		ProductionIssues: productionIssues,
	})
}

func defaultConfig() any {
	return &Config{
		APIBaseURL:              DefaultAPIBaseURL,
		WebhookToleranceSeconds: DefaultWebhookTolerance,
	}
}

// FromConfig returns the `stripe:` configuration on cfg, or the zero value if
// the module is not built or configured.
func FromConfig(cfg config.Config) Config {
	if v, ok := config.ExtensionValue[*Config](cfg, "stripe"); ok && v != nil {
		return *v
	}
	return Config{}
}

func applyEnv(lookup config.LookupEnv, v any) error {
	c := v.(*Config)
	if val, ok := lookup("HYDRO_STRIPE_SECRET_KEY"); ok && strings.TrimSpace(val) != "" {
		c.SecretKey = strings.TrimSpace(val)
	}
	if val, ok := lookup("HYDRO_STRIPE_WEBHOOK_SECRET"); ok && strings.TrimSpace(val) != "" {
		c.WebhookSecret = strings.TrimSpace(val)
	}
	if val, ok := lookup("HYDRO_STRIPE_SUCCESS_URL"); ok && strings.TrimSpace(val) != "" {
		c.SuccessURL = strings.TrimSpace(val)
	}
	if val, ok := lookup("HYDRO_STRIPE_CANCEL_URL"); ok && strings.TrimSpace(val) != "" {
		c.CancelURL = strings.TrimSpace(val)
	}
	if val, ok := lookup("HYDRO_STRIPE_API_BASE_URL"); ok && strings.TrimSpace(val) != "" {
		c.APIBaseURL = strings.TrimRight(strings.TrimSpace(val), "/")
	}
	return nil
}

func validateExtension(cfg config.Config, v any) error {
	c := v.(*Config)
	if !c.Enabled() {
		return nil
	}
	if strings.TrimSpace(c.WebhookSecret) == "" {
		return errors.New("stripe: webhook_secret is required once secret_key is set")
	}
	if err := validateHTTPURL("stripe.success_url", c.SuccessURL); err != nil {
		return err
	}
	if err := validateHTTPURL("stripe.cancel_url", c.CancelURL); err != nil {
		return err
	}
	if u := strings.TrimSpace(c.APIBaseURL); u != "" {
		if err := validateHTTPURL("stripe.api_base_url", u); err != nil {
			return err
		}
	}
	if strings.HasPrefix(strings.TrimSpace(cfg.HTTP.PublicOrigin), "https://") {
		if !strings.HasPrefix(c.apiBaseURL(), "https://") {
			return errors.New("stripe: api_base_url must use https under an HTTPS public origin")
		}
	}
	return nil
}

func validateHTTPURL(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%s is required", field)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return fmt.Errorf("%s must be a valid http(s) URL", field)
	}
	return nil
}

func productionIssues(_ config.Config, _ config.LookupEnv, v any) []string {
	c := v.(*Config)
	if !c.Enabled() {
		return nil
	}
	var issues []string
	if config.IsInsecureSecret(c.SecretKey) {
		issues = append(issues, "stripe.secret_key is empty or set to CHANGE_ME")
	}
	if config.IsInsecureSecret(c.WebhookSecret) {
		issues = append(issues, "stripe.webhook_secret is empty or set to CHANGE_ME")
	}
	if strings.Contains(strings.ToLower(c.SecretKey), "placeholder") || config.IsPlaceholderText(c.SuccessURL) || config.IsPlaceholderText(c.CancelURL) {
		issues = append(issues, "stripe config still contains placeholder values")
	}
	return issues
}
