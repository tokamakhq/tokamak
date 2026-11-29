package httpapi

import (
	"errors"
	"strconv"
	"strings"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/serviceruntime"
)

// selfServeConfig is P2's configuration: how this deployment takes cards.
//
// Every value here is published to the web client through GET /v1/billing/config
// except the auto top-up cadence, which is the job's. The publishable key is the
// one Stripe credential that is MEANT to reach a browser; its band is still
// checked at boot against the deployment's, because a live key in a test
// deployment has browsers confirming real charges against intents this service
// created in test mode.
type selfServeConfig struct {
	// DefaultProvider is where new purchases go (MP-5), and the payments switch:
	// unset, LoadConfig drops every provider credential and the deposit surface
	// stays unregistered. Never inferred in either direction: guessing it would
	// decide which company charges a customer's card from the order two
	// environment variables happened to be set in. Switching it is the
	// activation step of the multi-provider plan and is gated on the web release.
	DefaultProvider string
	// PublishableKey is Stripe's `pk_test_…` / `pk_live_…`. EMPTY IS ALLOWED, and
	// then this deployment simply does not offer in-page card entry through
	// Stripe: the config route reports "", the default card entry falls back to
	// Checkout (see cardEntry), and a client that asks for `elements` ANYWAY is
	// refused 503 `card_entry_unavailable` rather than handed an intent nobody can
	// confirm.
	PublishableKey string
	// CardEntry is the default surface: `elements` (in-page) or `checkout`
	// (hosted). A purchase request may name either explicitly.
	CardEntry billing.CardEntryMode
	// ReceiptMode says which receipt links deposit DTOs publish: `both`, `stripe`
	// or `tokamak`.
	ReceiptMode billing.ReceiptMode
	// AutoTopupMaxFailures is the consecutive-decline count at which a wallet's
	// auto top-up is switched off.
	AutoTopupMaxFailures int

	rawCardEntry            string
	rawReceiptMode          string
	rawAutoTopupMaxFailures string
}

func loadSelfServeConfig() selfServeConfig {
	c := selfServeConfig{
		DefaultProvider: serviceruntime.Env("TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER", ""),
		PublishableKey:  serviceruntime.Env("TOKAMAK_BILLING_STRIPE_PUBLISHABLE_KEY", ""),
		// No default here, deliberately: cardEntry() resolves an unset value from
		// the deployment's capability, and validate() treats an EXPLICIT
		// Stripe "elements" without a publishable key as a boot failure. Defaulting the
		// string to "elements" would make those two cases indistinguishable and
		// refuse to boot every stack that never configured Elements.
		rawCardEntry:         serviceruntime.Env("TOKAMAK_BILLING_CARD_ENTRY", ""),
		rawReceiptMode:       serviceruntime.Env("TOKAMAK_BILLING_RECEIPT_MODE", "both"),
		AutoTopupMaxFailures: serviceruntime.IntEnv("TOKAMAK_BILLING_AUTOTOPUP_MAX_FAILURES", 2),
		// The raw text is kept so validate can tell an operator's explicit "0"
		// from a config built in code with the field left unset.
		rawAutoTopupMaxFailures: serviceruntime.Env("TOKAMAK_BILLING_AUTOTOPUP_MAX_FAILURES", ""),
	}
	// Parsed leniently here and STRICTLY in validate: LoadConfig has no error
	// return, and a misspelling must be a boot failure rather than a silent
	// default.
	c.CardEntry, _ = billing.ParseCardEntryMode(c.rawCardEntry)
	c.ReceiptMode, _ = billing.ParseReceiptMode(c.rawReceiptMode)
	return c
}

// validate refuses a spelling this binary does not implement. A default here
// would boot the deployment on a mode nobody configured.
func (c selfServeConfig) validate() error {
	if raw := strings.TrimSpace(c.rawCardEntry); raw != "" {
		if _, ok := billing.ParseCardEntryMode(raw); !ok {
			return errors.New("TOKAMAK_BILLING_CARD_ENTRY must be \"elements\" or \"checkout\"; got " + raw)
		}
	}
	// Explicit Stripe elements mode needs its publishable key at boot. Airwallex
	// uses the customer/intent credentials returned by its adapter and does not
	// need a Stripe key. An unset mode follows provider capability (see cardEntry).
	if strings.TrimSpace(c.rawCardEntry) == string(billing.CardEntryElements) &&
		c.defaultProvider() != billing.ProviderAirwallex &&
		strings.TrimSpace(c.PublishableKey) == "" {
		return errors.New(
			"TOKAMAK_BILLING_CARD_ENTRY=elements with Stripe as the default requires TOKAMAK_BILLING_STRIPE_PUBLISHABLE_KEY: " +
				"Stripe in-page card entry cannot be confirmed without its publishable key. Set the key, " +
				"or leave TOKAMAK_BILLING_CARD_ENTRY unset to serve Checkout")
	}
	if raw := strings.TrimSpace(c.rawReceiptMode); raw != "" {
		if _, ok := billing.ParseReceiptMode(raw); !ok {
			return errors.New("TOKAMAK_BILLING_RECEIPT_MODE must be \"both\", \"provider\" (alias \"stripe\") " +
				"or \"tokamak\"; got " + raw)
		}
	}
	if raw := strings.TrimSpace(c.DefaultProvider); raw != "" {
		if _, ok := billing.ParseProviderName(raw); !ok {
			return errors.New("TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER must be \"stripe\" or \"airwallex\"; got " + raw)
		}
	}
	if c.AutoTopupMaxFailures < 0 {
		return errors.New("TOKAMAK_BILLING_AUTOTOPUP_MAX_FAILURES must not be negative")
	}
	// An EXPLICIT zero is refused. The env default is 2, so "0" in the environment
	// is an operator's own value — and the two sites that consume the figure treat
	// `<= 0` as "use the default", which would silently turn "switch off after the
	// first decline" into "after the second". Refused at boot, where the operator
	// is looking, rather than coerced downstream where nothing would say so; "after
	// the first decline" is spelled 1. A config built in code with the field unset
	// (the raw text empty) keeps the default, which is what every test relies on.
	if strings.TrimSpace(c.rawAutoTopupMaxFailures) != "" && c.AutoTopupMaxFailures < 1 {
		return errors.New("TOKAMAK_BILLING_AUTOTOPUP_MAX_FAILURES must be at least 1 " +
			"(the consecutive-decline count at which auto top-up switches itself off); got " +
			strconv.Itoa(c.AutoTopupMaxFailures))
	}
	return nil
}

// cardEntry returns the configured mode with the default applied.
//
// Airwallex defaults to its in-page drop-in. Stripe defaults to Elements when
// its publishable key is present, otherwise Checkout. Explicit Stripe Elements
// requires the key at boot; Airwallex does not use that key.
func (c selfServeConfig) cardEntry() billing.CardEntryMode {
	if c.CardEntry == "" {
		// The default follows the DEFAULT provider's browser half: Stripe's needs
		// the publishable key, Airwallex's drop-in needs nothing this config holds.
		switch c.defaultProvider() {
		case billing.ProviderAirwallex:
			return billing.CardEntryElements
		default:
			if strings.TrimSpace(c.PublishableKey) == "" {
				return billing.CardEntryCheckout
			}
			return billing.CardEntryElements
		}
	}
	return c.CardEntry
}

// defaultProvider is the parsed TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER, or ""
// when unset. The registry refuses boot on "" whenever a provider is configured.
func (c selfServeConfig) defaultProvider() billing.ProviderName {
	p, _ := billing.ParseProviderName(c.DefaultProvider)
	return p
}

// receiptMode returns the configured mode with the default applied.
func (c selfServeConfig) receiptMode() billing.ReceiptMode {
	if c.ReceiptMode == "" {
		return billing.ReceiptModeBoth
	}
	return c.ReceiptMode
}
