// Package api serves the HTTP surface: order creation and status, the SEP-1
// stellar.toml, SEP-10 authentication, and the trustline preflight.
package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Rinku-Labs/linq-stellar/internal/money"
	"github.com/Rinku-Labs/linq-stellar/internal/payout"
	"github.com/Rinku-Labs/linq-stellar/internal/sep"
	"github.com/Rinku-Labs/linq-stellar/internal/stellar"
	"github.com/Rinku-Labs/linq-stellar/internal/store"
	"github.com/Rinku-Labs/linq-stellar/internal/wake"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Server holds the dependencies the handlers need.
type Server struct {
	DB    *gorm.DB
	Chain *stellar.Client
	Auth  *sep.Authenticator // nil when SEP-10 is not configured
	TOML  sep.TOMLConfig

	// DepositLookup asks the Linq backend whether an address is one of its
	// deposit accounts. Consumer-app orders live there rather than here, so
	// without it fee sponsorship would refuse every one of them. Optional: with
	// no lookup configured only this service's own orders are sponsored.
	DepositLookup DepositLookup
	// Rates prices orders taken on /v1. Nil refuses them: there is no other rate
	// an issued key's order may use.
	Rates RateSource

	HomeDomain    string
	DepositWindow time.Duration
	// URISigner signs SEP-7 payment requests. Optional: unsigned URIs still
	// work, wallets just show them as unverified.
	URISigner *sep.URISigner
	// OrdersAPIKey guards order creation and lookup. Every other route stays
	// open: the toml and trustline preflight are meant for anyone to call, and
	// SEP-10 is its own authentication. Required by cmd/server before it will
	// listen — never zero-value in a running server.
	OrdersAPIKey string
	// PublicAPIEnabled serves /v1 and /admin. Off by default, because an order
	// taken on /v1 moves money: switching it off removes the routes outright,
	// whatever keys exist, and the legacy routes do not depend on it.
	PublicAPIEnabled bool
	// AdminAPIKey guards /admin. Empty refuses every admin request.
	AdminAPIKey string
	// ReviewerPassword opens the read-only /reconciliation page. Empty means the
	// page is not served at all.
	ReviewerPassword string
	// Proof is whose orders /reconciliation/proof shows. A zero IntegratorID
	// means the proof page says it isn't set up.
	Proof store.ProofScope
	// ProofDemoIntegrator is the Linq test integrator the failure demos ran on.
	ProofDemoIntegrator string
	// Now is the clock for credentials and rate limits. Nil means time.Now.
	Now func() time.Time
	Log *slog.Logger
	// CORSAllowedOrigins may read responses from every route outside
	// publicCORSPaths. Empty allows no cross-origin browser reads there.
	CORSAllowedOrigins []string
	// Wake tells the worker deployment there is something to do — a new order
	// to watch, a pooled account to replace. Optional: without it the worker
	// still finds both on its next pass.
	Wake *wake.Bus
}

// requireAPIKey wraps a handler with the shared-secret check for order routes.
//
// Without this, POST /orders is a free way to make the sponsor pay reserves
// for an account nobody ever funds — cheap to spam, and each one sits there
// until its deposit window expires. The comparison is constant-time so a
// caller cannot learn the key one byte at a time from response latency.
func (s *Server) requireAPIKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		provided := r.Header.Get("X-API-Key")
		if provided == "" ||
			subtle.ConstantTimeCompare([]byte(provided), []byte(s.OrdersAPIKey)) != 1 {
			writeError(w, http.StatusUnauthorized, "invalid or missing X-API-Key")
			return
		}
		next(w, withCaller(r, caller{integratorID: store.LegacyIntegratorID}))
	}
}

// Routes returns the service's HTTP handler.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// SEP-1. Served at the well-known path so wallets and anchors can discover
	// the keys that verify SEP-7 requests and SEP-10 challenges.
	mux.HandleFunc("GET /.well-known/stellar.toml", s.handleTOML)

	// SEP-10.
	mux.HandleFunc("GET /sep10/auth", s.handleChallenge)
	mux.HandleFunc("POST /sep10/auth", s.handleVerify)

	mux.HandleFunc("GET /stellar/trustline", s.handleTrustline)
	// Unauthenticated by design; the transaction is the credential. See
	// handleSubmit.
	mux.HandleFunc("POST /stellar/submit", s.handleSubmit)
	mux.HandleFunc("POST /orders", s.requireAPIKey(s.handleCreateOrder))
	mux.HandleFunc("GET /orders/{id}", s.requireAPIKey(s.handleOrderStatus))

	if s.ReviewerPassword != "" {
		s.reconciliationRoutes(mux)
	}
	if s.PublicAPIEnabled {
		s.publicRoutes(mux)
	}

	// Preflight for the routes browsers call cross-origin. Registered
	// explicitly because ServeMux matches on method, so an OPTIONS request
	// would otherwise fall through to 405 and the real request never happens.
	mux.HandleFunc("OPTIONS /", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	return s.withCORS(logRequests(s.Log, mux))
}

// publicCORSPaths answer any origin. Each is public by design and carries no
// credential a browser could be tricked into sending:
//
//   - stellar.toml: SEP-1 requires Access-Control-Allow-Origin: * so any wallet
//     can discover our signing keys.
//   - /sep10/auth: SEP-10 is called by wallets on other domains; that is why
//     WEB_AUTH_ENDPOINT is published in the toml.
//   - /stellar/trustline: a read-only preflight anyone may run.
var publicCORSPaths = map[string]bool{
	"/.well-known/stellar.toml": true,
	"/sep10/auth":               true,
	"/stellar/trustline":        true,
}

// DefaultCORSAllowedOrigins are the Linq web apps that call this service from a
// browser. CORS_ALLOWED_ORIGINS replaces the list when set. The staging site is
// left out: production never trusts a staging origin (security assessment F-04).
// A staging deployment of this service sets CORS_ALLOWED_ORIGINS itself.
var DefaultCORSAllowedOrigins = []string{
	"https://app.uselinq.xyz",
	"https://uselinq.xyz",
	"https://www.uselinq.xyz",
}

// withCORS lets browsers read responses cross-origin. The public paths above
// answer any origin. Every other route answers only an origin in
// s.CORSAllowedOrigins, so an unlisted site's script cannot read order, key,
// admin or reconciliation responses. Server-to-server callers send no Origin
// and are unaffected.
func (s *Server) withCORS(next http.Handler) http.Handler {
	allowed := make(map[string]bool, len(s.CORSAllowedOrigins))
	for _, o := range s.CORSAllowedOrigins {
		allowed[o] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Add("Vary", "Origin")
		origin := r.Header.Get("Origin")
		switch {
		case publicCORSPaths[r.URL.Path]:
			h.Set("Access-Control-Allow-Origin", "*")
		case origin != "" && allowed[origin]:
			h.Set("Access-Control-Allow-Origin", origin)
		}
		if h.Get("Access-Control-Allow-Origin") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, Authorization")
			h.Set("Access-Control-Max-Age", "86400")
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleTOML(w http.ResponseWriter, r *http.Request) {
	// CORS is applied for every route by withCORS.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, s.TOML.RenderTOML())
}

func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil {
		writeError(w, http.StatusNotImplemented, "SEP-10 is not configured on this deployment")
		return
	}
	account := r.URL.Query().Get("account")
	challenge, err := s.Auth.Challenge(account, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"transaction":        challenge,
		"network_passphrase": s.TOML.NetworkPassphrase,
	})
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil {
		writeError(w, http.StatusNotImplemented, "SEP-10 is not configured on this deployment")
		return
	}
	var body struct {
		Transaction string `json:"transaction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	token, account, err := s.Auth.Verify(body.Transaction)
	if err != nil {
		// Deliberately vague to the caller: which check failed is useful to an
		// attacker probing the handshake and useless to a legitimate wallet.
		s.Log.Info("sep10 verification failed", "error", err)
		writeError(w, http.StatusUnauthorized, "challenge verification failed")
		return
	}
	s.Log.Info("sep10 authenticated", "account", account)
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

// handleTrustline reports whether an address can receive USDC.
//
// The distinction between the two failure modes is the point. "This address
// cannot receive USDC" is an answer; "Horizon is unreachable" is not, and
// returning the second as the first would turn a merchant away over a network
// blip.
func (s *Server) handleTrustline(w http.ResponseWriter, r *http.Request) {
	address := r.URL.Query().Get("address")
	if address == "" {
		writeError(w, http.StatusBadRequest, "address is required")
		return
	}

	trusts, err := s.Chain.TrustsUSDC(address)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable,
			"could not check the address right now; try again shortly")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"address":     address,
		"trustsUSDC":  trusts,
		"assetCode":   "USDC",
		"assetIssuer": s.Chain.USDCAsset().Issuer,
	})
}

// DepositLookup reports whether an address is a deposit account the Linq
// backend minted and is still expecting payment into.
type DepositLookup interface {
	LookupDepositAddress(address string) (payout.KnownDepositAddress, error)
}

// RateSource is the NGN per USDC this service quotes at.
type RateSource interface {
	Rate() (float64, error)
}

// CreateOrderRequest is the payload for a new Stellar off-ramp order. On /v1 the
// caller sends one amount and no rate; see refuseCallerQuote.
type CreateOrderRequest struct {
	AmountNGN      float64 `json:"amountNgn"`
	AmountUSDC     float64 `json:"amountUsdc"`
	Rate           float64 `json:"rate"`
	BusinessID     uint    `json:"businessId"`
	BankCode       string  `json:"bankCode"`
	BankAccount    string  `json:"bankAccount"`
	AccountName    string  `json:"accountName"`
	BankName       string  `json:"bankName"`
	Currency       string  `json:"currency"`
	CustomerRef    string  `json:"customerRef"`
	RefundAddress  string  `json:"refundAddress"`
	ManualDeposit  bool    `json:"manualDeposit"`
	IdempotencyKey string  `json:"idempotencyKey"`
	// TestFailure makes this order's payout fail on purpose (SD-4): transient
	// fails the first attempt, terminal every one, so the order is refunded.
	// Only an integrator with allow_failure_injection may ask, which is Linq's
	// own test accounts: a reviewer on the test deployment can try the failure
	// paths with only a key. Set at creation, before any payout can start.
	TestFailure string `json:"testFailure"`
}

func (s *Server) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	var req CreateOrderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	ownQuote := callerOf(r).legacy()
	if !ownQuote {
		manualAllowed := false
		if req.ManualDeposit {
			var err error
			if manualAllowed, err = s.manualDepositAllowed(integratorID(r)); err != nil {
				writeError(w, http.StatusInternalServerError, "could not check the integrator")
				return
			}
		}
		if err := refuseCallerQuote(req, manualAllowed); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := validateCreate(req, ownQuote); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Idempotency first: a retried create must return the original order rather
	// than provision a second deposit account and leave the first stranded.
	var existing store.Order
	err := s.DB.Omit("encrypted_seed").Where("integrator_id = ? AND idempotency_key = ?", integratorID(r), req.IdempotencyKey).First(&existing).Error
	if err == nil {
		s.writeOrder(w, r, http.StatusOK, &existing)
		return
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		writeError(w, http.StatusInternalServerError, "could not check for an existing order")
		return
	}

	// Before anything is priced or provisioned: an order that asked to fail
	// and can't is refused, never quietly made to succeed.
	if req.TestFailure != "" {
		allowed, err := store.FailureInjectionAllowed(s.DB, integratorID(r))
		if err != nil {
			s.Log.Error("could not check failure injection", "integrator", integratorID(r), "error", err)
			writeError(w, http.StatusServiceUnavailable, "could not check this account right now; try again shortly")
			return
		}
		if !allowed {
			writeError(w, http.StatusForbidden, "testFailure is only for test accounts that allow it")
			return
		}
	}

	// A refund address that cannot receive USDC is worth catching now, while
	// the payer is still here, rather than after a payout has failed.
	if req.RefundAddress != "" {
		trusts, err := s.Chain.TrustsUSDC(req.RefundAddress)
		if err == nil && !trusts {
			writeError(w, http.StatusBadRequest,
				"refundAddress cannot receive USDC: it needs a USDC trustline")
			return
		}
	}

	// After the idempotency check, so a retry keeps the rate it was first quoted
	// and costs no fetch. A rate that cannot be had stops the order here, before
	// anything is provisioned.
	rate := req.Rate
	if !ownQuote {
		rate, err = s.currentRate()
		if err != nil {
			s.Log.Error("could not get a rate for an order", "integrator", integratorID(r), "error", err)
			writeError(w, http.StatusServiceUnavailable,
				"could not get the current rate right now; try again shortly")
			return
		}
	}

	// The quote, struck before anything is provisioned. Whichever side the
	// caller supplied, the other is derived here and both are then fixed for
	// the life of the order.
	//
	// The USDC side rounds UP (money.QuoteUSDC) rather than to nearest. That
	// direction is the difference between asking a payer for 0.073303 USDC
	// against a ₦100 invoice and asking for 0.07 — the second is 4.5% short,
	// and it was the merchant who absorbed the difference.
	//
	// Quoting first also means a quote that cannot be struck costs nothing: an
	// unquotable order used to reach this point only after the sponsor had
	// already paid the reserves for an account nobody would ever fund.
	amountUSDC, amountNGN := req.AmountUSDC, req.AmountNGN
	if amountUSDC == 0 {
		amountUSDC, err = money.QuoteUSDC(amountNGN, rate)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		// A caller who names the USDC still gets it snapped to a precision the
		// network and the payer's wallet can both express exactly.
		amountUSDC = money.CeilUSDC(amountUSDC)
	}
	if amountNGN == 0 {
		amountNGN = money.QuoteNGN(amountUSDC, rate)
	} else {
		amountNGN = money.RoundNGN(amountNGN)
	}

	orderID := uuid.NewString()

	deposit, err := s.depositAccount(orderID)
	if err != nil {
		s.Log.Error("could not prepare a deposit account", "order", orderID, "error", err)
		writeError(w, http.StatusServiceUnavailable,
			"could not prepare a deposit address right now; try again shortly")
		return
	}

	order := store.Order{
		ID:              orderID,
		IntegratorID:    integratorID(r),
		BusinessID:      req.BusinessID,
		IdempotencyKey:  req.IdempotencyKey,
		CustomerRef:     req.CustomerRef,
		Status:          store.StateAwaitingDeposit,
		AmountUSDC:      amountUSDC,
		AmountNGN:       amountNGN,
		QuotedUSDC:      amountUSDC,
		QuotedNGN:       amountNGN,
		Rate:            rate,
		FeeUSDC:         0, // Stellar is the zero-fee rail; stored, not implied
		DepositAddress:  deposit.Address,
		EncryptedSeed:   deposit.EncryptedSeed,
		ProvisionTxHash: deposit.ProvisionTxHash,
		RefundAddress:   req.RefundAddress,
		BankCode:        req.BankCode,
		BankAccount:     req.BankAccount,
		AccountName:     req.AccountName,
		BankName:        req.BankName,
		Currency:        defaultString(req.Currency, "NGN"),
		ManualDeposit:   req.ManualDeposit,
		InducedFailure:  req.TestFailure,
		DepositDeadline: time.Now().UTC().Add(s.DepositWindow),
	}

	if err := s.DB.Create(&order).Error; err != nil {
		// The account exists on-chain but no order references it. A pooled one
		// goes back on the shelf; an inline one is only recoverable from the
		// log, so its seed reference is written there.
		if deposit.PoolID != 0 {
			if relErr := store.ReleasePoolAccount(s.DB, deposit.PoolID); relErr != nil {
				s.Log.Error("could not return a claimed deposit account to the pool",
					"account", deposit.Address, "error", relErr)
			}
		}
		s.Log.Error("provisioned an account but could not save the order",
			"address", deposit.Address, "provisionTx", deposit.ProvisionTxHash, "error", err)
		writeError(w, http.StatusInternalServerError, "could not create the order")
		return
	}

	s.Log.Info("stellar order created",
		"order", order.ID,
		"account", deposit.Address,
		"source", deposit.Source,
		"amountUsdc", order.QuotedUSDC,
		"amountNgn", order.QuotedNGN,
		"rate", order.Rate,
		"deadline", order.DepositDeadline.Format(time.RFC3339))

	// Tell the worker there is an account to watch. Without this the order
	// waits for the deposit streamer's next unprompted pass, which on a quiet
	// service is up to two minutes — all of it while the payer is already
	// looking at the address and may already have sent to it.
	s.Wake.Signal(wake.Deposits)

	s.writeOrder(w, r, http.StatusCreated, &order)
}

func (s *Server) currentRate() (float64, error) {
	if s.Rates == nil {
		return 0, errors.New("no rate source is configured")
	}
	return s.Rates.Rate()
}

// depositAccount is where an order's Stellar address comes from.
//
// The pool holds accounts that are already on-chain with a USDC trustline, so
// the usual path is a single claimed row and no Horizon call at all — order
// creation went from around eight seconds to a database round-trip.
//
// An empty pool provisions inline, exactly as this did before the pool existed.
// That is the whole reason the pool is allowed to be a buffer rather than a
// dependency: a payer waits, which is bad, instead of being turned away, which
// is worse.
func (s *Server) depositAccount(orderID string) (depositAccount, error) {
	started := time.Now()

	claimed, err := store.ClaimPoolAccount(s.DB, orderID)
	switch {
	case err == nil:
		s.Wake.Signal(wake.Pool) // one fewer ready; ask for a replacement now
		s.Log.Info("claimed a pooled deposit account",
			"order", orderID, "account", claimed.Address,
			"elapsed_ms", time.Since(started).Milliseconds())
		return depositAccount{
			Address:         claimed.Address,
			EncryptedSeed:   claimed.EncryptedSeed,
			ProvisionTxHash: claimed.ProvisionTxHash,
			PoolID:          claimed.ID,
			Source:          "pool",
		}, nil
	case !errors.Is(err, store.ErrPoolEmpty):
		// A pool that cannot be read is a database problem, and provisioning
		// inline would paper over it while still serving the order. Say so, and
		// carry on down the slow path.
		s.Log.Error("could not read the deposit account pool", "order", orderID, "error", err)
	default:
		s.Log.Warn("deposit account pool is empty; provisioning inline",
			"order", orderID)
	}

	address, encryptedSeed, err := s.Chain.GenerateAccount()
	if err != nil {
		return depositAccount{}, fmt.Errorf("generate deposit account: %w", err)
	}

	// Provision before the address is ever shown. An unprovisioned address
	// rejects USDC, so publishing one would take the payer's payment and bounce
	// it.
	provisionTx, err := s.Chain.Provision(encryptedSeed)
	if err != nil {
		return depositAccount{}, fmt.Errorf("provision %s: %w", address, err)
	}

	s.Log.Info("provisioned a deposit account inline",
		"order", orderID, "account", address, "tx", provisionTx,
		"elapsed_ms", time.Since(started).Milliseconds())

	return depositAccount{
		Address:         address,
		EncryptedSeed:   encryptedSeed,
		ProvisionTxHash: provisionTx,
		Source:          "inline",
	}, nil
}

// depositAccount is one usable Stellar address, and where it came from.
type depositAccount struct {
	Address         string
	EncryptedSeed   string
	ProvisionTxHash string
	// PoolID is the pool row this came from, or zero when it was provisioned
	// inline. Needed to put it back if the order it was claimed for is never
	// saved.
	PoolID uint
	// Source is "pool" or "inline", logged so the pool's hit rate — and
	// therefore whether it is sized correctly — is visible without a query.
	Source string
}

func (s *Server) handleOrderStatus(w http.ResponseWriter, r *http.Request) {
	var order store.Order
	if err := s.DB.Omit("encrypted_seed").First(&order, "id = ? AND integrator_id = ?", r.PathValue("id"), integratorID(r)).Error; err != nil {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if callerOf(r).legacy() {
		s.writeOrder(w, r, http.StatusOK, &order)
		return
	}
	// /v1 also lists every payout reference used, so an integrator can see a
	// retry was a new payout. The legacy route's body stays as it was.
	attempts, err := store.PayoutAttempts(s.DB, order.ID)
	if err != nil {
		s.Log.Warn("could not load payout attempts", "order", order.ID, "error", err)
	}
	if attempts == nil {
		attempts = []store.PayoutAttempt{}
	}
	s.writeOrderWith(w, r, http.StatusOK, &order, map[string]any{"payoutAttempts": attempts})
}

// writeOrder renders an order along with the SEP-7 URI a wallet can scan.
//
// The URI is built here rather than by the caller because this service already
// knows the destination, asset, amount and memo. A frontend that assembled it
// would be reconstructing facts it had to be told, and would be the second
// place a wrong asset issuer could creep in.
func (s *Server) writeOrder(w http.ResponseWriter, r *http.Request, status int, o *store.Order) {
	s.writeOrderWith(w, r, status, o, nil)
}

// writeOrderWith is writeOrder with extra fields added to the body.
func (s *Server) writeOrderWith(w http.ResponseWriter, r *http.Request, status int, o *store.Order, extra map[string]any) {
	payload := map[string]any{
		"id":             o.ID,
		"status":         o.Status,
		"depositAddress": o.DepositAddress,
		"amountUsdc":     o.AmountUSDC,
		"amountNgn":      o.AmountNGN,
		// The quote is published alongside the running amounts, not folded into
		// them. Before a deposit the two agree; after one, amountUsdc is what
		// arrived and quotedUsdc is what was asked for, and a caller that wants
		// to show a payer "you sent 0.07 of the 0.073303 due" needs both.
		"quotedUsdc":      o.QuotedUSDC,
		"quotedNgn":       o.QuotedNGN,
		"rate":            o.Rate,
		"feeUsdc":         o.FeeUSDC,
		"currency":        o.Currency,
		"assetCode":       "USDC",
		"assetIssuer":     s.Chain.USDCAsset().Issuer,
		"depositDeadline": o.DepositDeadline,
		"createdAt":       o.CreatedAt,
		"updatedAt":       o.UpdatedAt,
	}
	if o.DepositTxHash != "" {
		payload["depositTxHash"] = o.DepositTxHash
	}
	if o.SweepTxHash != "" {
		payload["sweepTxHash"] = o.SweepTxHash
	}
	// The three things a finished order is actually asked about: did the naira
	// arrive, where did the crypto go if it did not, and why. The status alone
	// answers none of them, and the poller is the only view a payer who closed
	// the checkout tab will ever get.
	if o.PayoutReference != "" {
		payload["payoutReference"] = o.PayoutReference
	}
	if o.RefundTxHash != "" {
		payload["refundTxHash"] = o.RefundTxHash
	}
	if destination := refundDestination(o); destination != "" {
		payload["refundDestination"] = destination
	}
	// Only present when it happened, so a caller cannot mistake the ordinary
	// false for "we checked and it was fine" on an order predating the check.
	if o.Underpaid {
		payload["underpaid"] = true
		payload["shortfallNgn"] = o.ShortfallNGN
	}

	if o.DepositAddress != "" && !store.IsTerminal(o.Status) {
		uri, err := s.paymentURI(o)
		if err != nil {
			s.Log.Warn("could not build sep-7 uri", "order", o.ID, "error", err)
		} else {
			payload["paymentUri"] = uri
		}
	}

	// Every transition this order made, with timestamps. Served from the API
	// rather than left in container logs because the interesting questions —
	// how long a retry took, how quickly a failure reached a refund — are
	// questions about elapsed time between two moves, and a reviewer holding
	// an order id should be able to answer them without access to our logs.
	if events, err := store.StatusHistory(s.DB, o.ID); err != nil {
		s.Log.Warn("could not load status history", "order", o.ID, "error", err)
	} else if len(events) > 0 {
		if !callerOf(r).legacy() {
			usePublicReasons(events)
		}
		payload["statusHistory"] = events
		first, last := events[0].At, events[len(events)-1].At
		payload["statusHistorySeconds"] = last.Sub(first).Seconds()
		// The reason an order is where it is, taken from the move that put it
		// there. It is recorded on the transition rather than the order, because
		// an order carries one status and a history carries every explanation.
		if reason := latestReason(events); reason != "" {
			payload["statusReason"] = reason
		}
	}

	for k, v := range extra {
		payload[k] = v
	}
	writeJSON(w, status, payload)
}

func (s *Server) paymentURI(o *store.Order) (string, error) {
	uri, err := sep.BuildPayURI(sep.PayParams{
		Destination:  o.DepositAddress,
		Amount:       o.AmountUSDC,
		AssetCode:    "USDC",
		AssetIssuer:  s.Chain.USDCAsset().Issuer,
		Memo:         o.CustomerRef,
		Msg:          "Linq order " + o.ID,
		OriginDomain: s.HomeDomain,
	})
	if err != nil {
		return "", err
	}
	if s.URISigner == nil {
		return uri, nil
	}
	return s.URISigner.Sign(uri)
}

const maxIdempotencyKeyLength = 255

// manualDepositAllowed reports whether an integrator may create manualDeposit
// orders on /v1. See store.Integrator.AllowManualDeposit.
func (s *Server) manualDepositAllowed(integratorID string) (bool, error) {
	var integrator store.Integrator
	err := s.DB.Select("id", "allow_manual_deposit").First(&integrator, "id = ?", integratorID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return integrator.AllowManualDeposit, err
}

// refuseCallerQuote keeps the exchange rate out of a /v1 caller's hands.
// Settlement pays QuotedNGN once QuotedUSDC arrives, so whoever sets the rate, or
// both sides of the quote, decides what a deposit is worth: 0.01 USDC against
// ₦10,000,000 would otherwise be a valid order. A rate is refused rather than
// ignored so a caller never believes it locked a figure it did not.
//
// manualDeposit goes too: it pays for whatever arrives at the locked rate, which
// would be a free option against Linq, of any size, for the whole deposit window.
// The one exception is an integrator with AllowManualDeposit, set by hand for
// Linq's own backend, which already offers manual deposits to its businesses.
func refuseCallerQuote(r CreateOrderRequest, manualAllowed bool) error {
	switch {
	case r.ManualDeposit && !manualAllowed:
		return errors.New("manualDeposit is not available on this API")
	case r.Rate != 0:
		return errors.New("rate is set by this service; leave it out")
	case r.AmountNGN > 0 && r.AmountUSDC > 0:
		return errors.New("send one of amountNgn or amountUsdc, not both")
	}
	return nil
}

func validateCreate(r CreateOrderRequest, rateRequired bool) error {
	switch {
	case r.IdempotencyKey == "":
		return errors.New("idempotencyKey is required")
	case len(r.IdempotencyKey) > maxIdempotencyKeyLength:
		// The column's size. Caught here, because at the INSERT a deposit
		// account has already been taken or paid for.
		return errors.New("idempotencyKey is too long")
	case r.AmountNGN < 0 || r.AmountUSDC < 0:
		// A negative quote is covered by any deposit.
		return errors.New("amounts cannot be negative")
	case r.AmountNGN <= 0 && r.AmountUSDC <= 0:
		return errors.New("one of amountNgn or amountUsdc is required")
	case rateRequired && r.Rate <= 0:
		return errors.New("rate is required")
	case r.BankCode == "":
		return errors.New("bankCode is required")
	case r.BankAccount == "":
		return errors.New("bankAccount is required")
	case r.TestFailure != "" && r.TestFailure != store.InducedTransient && r.TestFailure != store.InducedTerminal:
		return errors.New("testFailure must be transient or terminal")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message})
}

func defaultString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Info("request", "method", r.Method, "path", r.URL.Path, "took", time.Since(start))
	})
}

// handleSubmit fee-bumps and submits a payment the payer has already signed.
//
// This is what makes "zero fees deducted from the user's wallet" literally
// true. Without it the payer signs their own transaction and pays its network
// fee; with it the sponsor is billed for the fee and the payer's account is
// touched for nothing but the USDC they meant to send.
//
// It is deliberately unauthenticated, because the caller is a browser and any
// key shipped there is public. The credential is the transaction itself: this
// will only pay a fee for a plain USDC payment into a deposit account this
// service minted and is currently expecting money for. Anything else is
// refused, so the worst an arbitrary caller can do is pay us.
func (s *Server) handleSubmit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Transaction string `json:"transaction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Transaction == "" {
		writeError(w, http.StatusBadRequest, "a signed transaction is required")
		return
	}

	intent, err := stellar.InspectUSDCPayment(body.Transaction, s.Chain.USDCAsset())
	if err != nil {
		s.Log.Info("refused to sponsor a transaction", "error", err)
		writeError(w, http.StatusBadRequest,
			"this service only sponsors USDC payments into its own deposit addresses")
		return
	}

	// At least one operation must pay a deposit account Linq owns and is still
	// expecting money for. Checking the state as well as the address matters: a
	// settled order's account has been merged away, so sponsoring a payment to
	// it would burn a fee on a transaction destined to fail.
	//
	// Only one, rather than all: the consumer app can attach a savings transfer
	// to the same transaction, paying the user's own savings address alongside
	// the deposit. Demanding every destination be ours would refuse exactly the
	// payments this exists to sponsor. The fee is a fixed few stroops per
	// operation either way, and the payment reaching us is what earns it.
	sponsored := false
	for _, destination := range intent.Destinations {
		ok, err := s.isAwaitingDeposit(destination)
		if err != nil {
			s.Log.Error("could not check deposit address", "destination", destination, "error", err)
			writeError(w, http.StatusServiceUnavailable, "could not verify the payment right now")
			return
		}
		if ok {
			sponsored = true
			break
		}
	}
	if !sponsored {
		s.Log.Info("refused to sponsor a payment to unknown addresses", "destinations", intent.Destinations)
		writeError(w, http.StatusBadRequest,
			"this service only sponsors payments into Linq deposit addresses")
		return
	}

	hash, err := s.Chain.FeeBumpAndSubmit(body.Transaction)
	if err != nil {
		s.Log.Error("could not submit fee-bumped payment", "error", err)
		writeError(w, http.StatusBadGateway, "the payment could not be submitted; nothing was sent")
		return
	}

	s.Log.Info("sponsored a payer's network fee", "tx", hash, "usdc", intent.Total)
	writeJSON(w, http.StatusOK, map[string]any{"hash": hash, "feeSponsored": true})
}

// isAwaitingDeposit reports whether an address is a Linq deposit account that
// is still expecting payment.
//
// This service's own orders are checked first because that is a local query.
// Orders created through the Linq backend — everything from the consumer app —
// are invisible here, so the backend is asked about anything unrecognised.
//
// A lookup failure is returned as an error rather than as "not ours". Treating
// an unreachable backend as a definite no would quietly stop sponsoring every
// consumer payment the moment it had a bad minute, and nobody would notice
// except payers, who would start paying their own fees again.
func (s *Server) isAwaitingDeposit(address string) (bool, error) {
	var count int64
	if err := s.DB.Model(&store.Order{}).
		Where("deposit_address = ? AND status = ?", address, store.StateAwaitingDeposit).
		Count(&count).Error; err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}

	if s.DepositLookup == nil {
		return false, nil
	}
	known, err := s.DepositLookup.LookupDepositAddress(address)
	if err != nil {
		return false, err
	}
	return known.Known && known.AwaitingDeposit, nil
}

// refundDestination is where this order's refund would go, or went.
//
// The payer's own account unless they named somewhere else — the same rule the
// chain worker applies, repeated here so a caller is told the address that will
// actually be used rather than only the one that was configured.
func refundDestination(o *store.Order) string {
	if o.RefundAddress != "" {
		return o.RefundAddress
	}
	return o.DepositFrom
}

// usePublicReasons replaces each move's stored reason with what an integrator may
// see. Notification rows stay: they describe deliveries to its own endpoint.
func usePublicReasons(events []store.StatusEvent) {
	for i := range events {
		if events[i].Kind == store.KindTransition {
			events[i].Reason = store.PublicReason(events[i].To, events[i].Reason)
		}
	}
}

// latestReason returns the explanation attached to this order's most recent
// transition, if it had one. events are oldest first, as StatusHistory returns
// them.
//
// Only transitions: a notification row names the status it reported, and its
// reason is about a delivery attempt rather than about the order.
func latestReason(events []store.StatusEvent) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == store.KindTransition && events[i].Reason != "" {
			return events[i].Reason
		}
	}
	return ""
}
