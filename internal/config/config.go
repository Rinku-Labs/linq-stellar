// Package config loads and validates service configuration from the
// environment.
//
// Everything is validated once at startup. A service that settles payments
// should refuse to start with a missing sponsor key rather than discover it
// when a payer is already waiting on a deposit address.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/stellar/go-stellar-sdk/network"
)

// The payout providers PAYOUT_PROVIDER can name.
const (
	// PayoutProviderLinq pays through the Linq backend's /internal/payout.
	PayoutProviderLinq = "linq"
	// PayoutProviderFake pays nothing: every payout is reported paid. It exists
	// for the testnet deployment (SD-7), and is refused on mainnet.
	PayoutProviderFake = "fake"
)

// Config is the full service configuration.
type Config struct {
	Port        string
	LogLevel    string
	DatabaseURL string
	// DBMaxOpenConns caps the server's connections to Postgres, so a burst of
	// requests queues for a connection instead of exhausting the database for
	// every other service on it. The cap is per instance. The worker is not capped.
	DBMaxOpenConns int

	HorizonURL        string
	NetworkPassphrase string
	USDCIssuer        string
	SponsorKey        string
	TreasuryWallet    string
	BaseFee           int64
	EncryptionKey     []byte

	ScanInterval  time.Duration
	DepositWindow time.Duration
	MaxStreams    int
	// AccountPoolSize is how many provisioned deposit accounts to keep ready
	// for incoming orders. Zero disables the pool, returning order creation to
	// provisioning inline — and to making the payer wait a ledger for it. Each
	// idle account holds about one XLM of sponsor reserves, all of it returned
	// when the account is merged back after settlement, so the standing cost is
	// a float rather than a spend.
	AccountPoolSize int

	LinqAPIURL    string
	LinqAPISecret string
	// PayoutProvider is PayoutProviderLinq unless PAYOUT_PROVIDER says
	// otherwise. PayoutProviderFake reports every payout as paid without
	// calling anyone, so it is only accepted on a test network.
	PayoutProvider string
	// TestRateNGN is the fixed naira-per-USDC rate a fake-provider deployment
	// quotes at (TEST_RATE_NGN), so it needs nothing from the Linq backend.
	// Refused beside the real provider: a fixed rate there would mis-price
	// real money.
	TestRateNGN float64

	// OrdersAPIKey guards POST /orders and GET /orders/{id} — the only routes
	// that create a deposit account or read one back. Left optional here
	// because the worker binary shares this struct and never serves HTTP; the
	// server binary is the one that requires it before it will listen.
	OrdersAPIKey string

	// PublicAPIEnabled serves /v1 and /admin. Off unless set to "true": orders
	// taken there move money, and turning it off must not touch the legacy
	// routes.
	PublicAPIEnabled bool
	// PayoutNewReferenceOnRetry gives each payout retry its own reference, so a
	// retry after a confirmed failure really pays. Off unless set to "true";
	// see payout.Worker.NewReferenceOnRetry.
	PayoutNewReferenceOnRetry bool
	// AdminAPIKey guards /admin, sent as X-Admin-Key. Empty refuses every admin
	// request; the server still starts, so the legacy routes never depend on it.
	AdminAPIKey string
	// CORSAllowedOrigins, from the comma-separated CORS_ALLOWED_ORIGINS, are the
	// browser origins allowed to read non-public routes. Nil when unset, and
	// cmd/server then uses the Linq web apps.
	CORSAllowedOrigins []string
	// ReviewerPassword opens the read-only /reconciliation page. Empty means the
	// page does not exist.
	ReviewerPassword string
	// Proof says whose orders the reviewer page's D4 proof shows: the
	// integrator (PROOF_INTEGRATOR_ID), optionally one business
	// (PROOF_BUSINESS_ID), from when routing was switched on (PROOF_SINCE,
	// RFC3339), and the Linq test integrator the failure demos ran on
	// (PROOF_DEMO_INTEGRATOR_ID). Unset, the proof page says it isn't set up.
	ProofIntegratorID     string
	ProofBusinessID       uint
	ProofSince            time.Time
	ProofDemoIntegratorID string

	HomeDomain       string
	WebAuthDomain    string
	SEP10SigningKey  string
	SEP10JWTSecret   []byte
	ChallengeTimeout time.Duration

	// MerchantWebhookURL is the Linq backend endpoint told about order status
	// changes. Empty disables notification: the service still settles, but
	// nothing downstream hears about it, which is only right for a local run.
	MerchantWebhookURL string
	// MerchantWebhookSecret signs those deliveries (HMAC-SHA256, hex, sent as
	// x-linq-signature). Must match the secret the backend verifies with.
	MerchantWebhookSecret string

	OrgName        string
	OrgURL         string
	OrgDescription string
	OrgEmail       string

	// Reconciliation, run by the worker. ReconcileInterval is how often a cycle
	// runs. The two call budgets bound one cycle's requests to Horizon and to
	// the payout provider; what a cycle cannot reach waits for the next one.
	// ReconcileSponsoredAccounts turns on the search for sponsored accounts
	// with no order behind them, which stays off until the sponsor is known not
	// to be shared with another service.
	ReconcileInterval          time.Duration
	ReconcileHorizonCalls      int
	ReconcilePayoutCalls       int
	ReconcileSponsoredAccounts bool
}

// minReviewerPasswordLen is the shortest REVIEWER_PASSWORD accepted. Short
// enough to type, because a reviewer types it; the sign-in limit
// (reviewerWrongPerMinute in internal/api) is what stops guessing.
const minReviewerPasswordLen = 12

// Load reads configuration from the environment.
//
// Errors are accumulated rather than returned one at a time, so a misconfigured
// deployment gets the whole list on the first boot instead of discovering the
// next missing variable on each restart.
func Load() (Config, error) {
	c := Config{
		Port:              env("PORT", "8080"),
		LogLevel:          env("LOG_LEVEL", "info"),
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		DBMaxOpenConns:    int(integer("DB_MAX_OPEN_CONNS", 20)),
		HorizonURL:        os.Getenv("STELLAR_HORIZON_URL"),
		NetworkPassphrase: os.Getenv("STELLAR_NETWORK_PASSPHRASE"),
		USDCIssuer:        os.Getenv("STELLAR_USDC_ISSUER"),
		SponsorKey:        os.Getenv("STELLAR_SPONSOR_KEY"),
		TreasuryWallet:    os.Getenv("STELLAR_TREASURY_WALLET"),
		EncryptionKey:     []byte(os.Getenv("ENCRYPTION_KEY")),
		LinqAPIURL:        os.Getenv("LINQ_API_URL"),
		LinqAPISecret:     os.Getenv("LINQ_INTERNAL_SECRET"),
		PayoutProvider:    env("PAYOUT_PROVIDER", PayoutProviderLinq),
		OrdersAPIKey:      os.Getenv("ORDERS_API_KEY"),
		PublicAPIEnabled:  os.Getenv("PUBLIC_API_ENABLED") == "true",
		AdminAPIKey:       os.Getenv("ADMIN_API_KEY"),

		PayoutNewReferenceOnRetry: os.Getenv("PAYOUT_NEW_REFERENCE_ON_RETRY") == "true",

		MerchantWebhookURL:   os.Getenv("MERCHANT_WEBHOOK_URL"),
		MerchantWebhookSecret: os.Getenv("MERCHANT_WEBHOOK_SECRET"),

		HomeDomain:        os.Getenv("SEP10_HOME_DOMAIN"),
		WebAuthDomain:     env("SEP10_WEB_AUTH_DOMAIN", os.Getenv("SEP10_HOME_DOMAIN")),
		SEP10SigningKey:   os.Getenv("SEP10_SIGNING_KEY"),
		SEP10JWTSecret:    []byte(os.Getenv("SEP10_JWT_SECRET")),
		OrgName:           env("ORG_NAME", "Linq"),
		OrgURL:            os.Getenv("ORG_URL"),
		OrgDescription:    os.Getenv("ORG_DESCRIPTION"),
		OrgEmail:          os.Getenv("ORG_EMAIL"),
		ScanInterval:      duration("STELLAR_SCAN_INTERVAL", 15*time.Second),
		DepositWindow:     duration("STELLAR_DEPOSIT_WINDOW", 30*time.Minute),
		ChallengeTimeout:  duration("SEP10_CHALLENGE_TIMEOUT", 5*time.Minute),
		BaseFee:           integer("STELLAR_BASE_FEE", 0),
		MaxStreams:        int(integer("STELLAR_MAX_STREAMS", 200)),
		AccountPoolSize:   int(integer("STELLAR_ACCOUNT_POOL", 10)),

		ReconcileInterval:          duration("RECONCILE_INTERVAL", 15*time.Minute),
		ReconcileHorizonCalls:      int(integer("RECONCILE_HORIZON_CALLS", 200)),
		ReconcilePayoutCalls:       int(integer("RECONCILE_PAYOUT_CALLS", 50)),
		ReconcileSponsoredAccounts: os.Getenv("RECONCILE_SPONSORED_ACCOUNTS") == "true",
		ReviewerPassword:              os.Getenv("REVIEWER_PASSWORD"),
		ProofIntegratorID:          os.Getenv("PROOF_INTEGRATOR_ID"),
		ProofBusinessID:            uint(integer("PROOF_BUSINESS_ID", 0)),
		ProofDemoIntegratorID:      os.Getenv("PROOF_DEMO_INTEGRATOR_ID"),
	}
	c.CORSAllowedOrigins = list("CORS_ALLOWED_ORIGINS")

	var problems []string
	if c.DatabaseURL == "" {
		problems = append(problems, "DATABASE_URL is required")
	}
	if c.SponsorKey == "" {
		problems = append(problems, "STELLAR_SPONSOR_KEY is required")
	}
	if c.TreasuryWallet == "" {
		problems = append(problems, "STELLAR_TREASURY_WALLET is required")
	}
	switch len(c.EncryptionKey) {
	case 16, 24, 32:
	default:
		problems = append(problems,
			fmt.Sprintf("ENCRYPTION_KEY must be 16, 24 or 32 bytes, got %d", len(c.EncryptionKey)))
	}
	testRate, testRateSet, testRateErr := decimal("TEST_RATE_NGN")
	switch c.PayoutProvider {
	case PayoutProviderLinq:
		if c.LinqAPIURL == "" {
			problems = append(problems, "LINQ_API_URL is required")
		}
		if c.LinqAPISecret == "" {
			problems = append(problems, "LINQ_INTERNAL_SECRET is required")
		}
		if testRateSet {
			problems = append(problems, "TEST_RATE_NGN is only for PAYOUT_PROVIDER=fake; real orders are priced by the Linq backend")
		}
	case PayoutProviderFake:
		// The fake reports payouts it never made. On mainnet a merchant would
		// be told they were paid, and the payer's USDC swept to treasury, with
		// no naira sent. An unset passphrase means mainnet to the Stellar
		// client, so the test network must be named.
		if c.NetworkPassphrase == "" || c.NetworkPassphrase == network.PublicNetworkPassphrase {
			problems = append(problems, "PAYOUT_PROVIDER=fake is refused on mainnet: it reports payouts as paid without paying anyone; set STELLAR_NETWORK_PASSPHRASE to the test network's")
		}
		switch {
		case testRateErr != nil:
			problems = append(problems, "TEST_RATE_NGN must be a number of naira per USDC")
		case !testRateSet || testRate <= 0:
			problems = append(problems, "TEST_RATE_NGN is required with PAYOUT_PROVIDER=fake: the naira per USDC test orders are quoted at")
		}
		c.TestRateNGN = testRate
	default:
		problems = append(problems, fmt.Sprintf("PAYOUT_PROVIDER must be %q or %q, got %q", PayoutProviderLinq, PayoutProviderFake, c.PayoutProvider))
	}
	// A cycle reads hundreds of things from Horizon. Run back to back, it would
	// spend the rate limit the settlement loops depend on.
	if c.ReconcileInterval < time.Minute {
		problems = append(problems, "RECONCILE_INTERVAL must be at least 1m")
	}
	if c.ReconcileHorizonCalls < 0 || c.ReconcilePayoutCalls < 0 {
		problems = append(problems, "RECONCILE_HORIZON_CALLS and RECONCILE_PAYOUT_CALLS cannot be negative")
	}
	// The password is the page's only lock, and it is given to people outside
	// the team. A short one could be guessed.
	if c.ReviewerPassword != "" && len(c.ReviewerPassword) < minReviewerPasswordLen {
		problems = append(problems, fmt.Sprintf("REVIEWER_PASSWORD must be at least %d characters", minReviewerPasswordLen))
	}
	// Ignoring the old name would take the page down without a word.
	if os.Getenv("REVIEWER_TOKEN") != "" {
		problems = append(problems, "REVIEWER_TOKEN was renamed REVIEWER_PASSWORD; set that and remove REVIEWER_TOKEN")
	}
	// Counting orders from the wrong moment would count orders that settled
	// elsewhere, so a time that can't be read stops the start.
	if v := os.Getenv("PROOF_SINCE"); v != "" {
		since, err := time.Parse(time.RFC3339, v)
		if err != nil {
			problems = append(problems, "PROOF_SINCE must be an RFC3339 time, such as 2026-11-09T10:00:00Z")
		}
		c.ProofSince = since
	}
	if (c.ProofIntegratorID == "") != c.ProofSince.IsZero() {
		problems = append(problems, "PROOF_INTEGRATOR_ID and PROOF_SINCE are set together")
	}

	if len(problems) > 0 {
		return Config{}, errors.New("config: " + strings.Join(problems, "; "))
	}
	return c, nil
}

// SEP10Enabled reports whether web authentication is configured.
//
// SEP-10 is optional: the deposit-address flow works without it, and a
// half-configured authenticator that answers challenges nothing can verify is
// worse than one that is plainly switched off.
func (c Config) SEP10Enabled() bool {
	return c.SEP10SigningKey != "" && len(c.SEP10JWTSecret) >= 32 && c.HomeDomain != ""
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// list reads a comma-separated value, dropping blanks. Nil when unset.
func list(key string) []string {
	var out []string
	for _, v := range strings.Split(os.Getenv(key), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func duration(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

// decimal reads an optional number, saying whether it was set and whether it
// could be read.
func decimal(key string) (value float64, set bool, err error) {
	v := os.Getenv(key)
	if v == "" {
		return 0, false, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	return f, true, err
}

func integer(key string, fallback int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}
