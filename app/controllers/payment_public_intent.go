package controllers

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/shopspring/decimal"
	"github.com/tertua/tupay/app/models"
	"github.com/tertua/tupay/pkg/logger"
	"github.com/tertua/tupay/pkg/utils"
	"github.com/tertua/tupay/platform/database"
	"github.com/tertua/tupay/platform/gateway"
)

// publicIntentRequest is the optional body for creating a public pay intent.
type publicIntentRequest struct {
	PaymentMethod string `json:"payment_method" validate:"omitempty,lte=32"`
	PayCurrency   string `json:"pay_currency" validate:"omitempty,lte=32"`
}

// createPublicGatewayIntent opens (or reuses) the gateway intent for an
// invoice's outstanding balance. method is the provider-neutral choice from
// the public page; an empty method keeps the default provider's behavior. The
// charge is converted to the provider's currency with the owner's manual rate
// when they differ.
func createPublicGatewayIntent(c fiber.Ctx, db database.Queries, link models.PaymentLink, invoice models.Invoice, balance decimal.Decimal, method, payCurrency string) error {
	method = normalizedPaymentMethod(method)
	settings, err := db.GetSettings(invoice.OrgID)
	if err != nil {
		return utils.Fail(c, fiber.StatusInternalServerError, "failed to load settings", nil)
	}
	gw, err := routePublicGateway(method, func(provider, m string) bool {
		return methodAllowedFor(provider, providerAllowlist(settings, provider), m)
	})
	if err != nil {
		return utils.Fail(c, fiber.StatusBadRequest, "unsupported payment method", nil)
	}
	spec, err := buildCharge(gw, invoice.Currency, balance, settings.UsdToIdr)
	if err != nil {
		return utils.Fail(c, fiber.StatusBadRequest, "currency conversion is not configured", nil)
	}
	applyEnabledMethods(&spec, gw)
	base := localOrderID(invoice.InvoiceNumber, publicIntentSuffix(link.Token, method, payCurrency))
	if method == "" {
		// Legacy default method: keep the pre-rename INV- intent reused
		// forever instead of opening a duplicate at the gateway. Dead
		// claims (failed before reaching the provider) and in-flight
		// claims are not returned as-is; they fall through to the claim
		// loop below, which adopts or joins them.
		if existing, err := db.GetTransaction(base); err == nil && !isDeadClaim(existing) {
			if existing.Status == publicIntentProcessing {
				if winner := waitForClaim(c.Context(), db, base, balance, nil); winner != nil {
					return utils.OK(c, fiber.StatusOK, publicIntentResponse(*winner))
				}
			} else {
				return utils.OK(c, fiber.StatusOK, publicIntentResponse(existing))
			}
		}
		if existing, err := db.GetTransaction(legacyLocalOrderID(invoice.InvoiceNumber, link.Token[:8])); err == nil {
			return utils.OK(c, fiber.StatusOK, publicIntentResponse(existing))
		}
	}
	// Money path: the order id is claimed in the database BEFORE calling the
	// provider, so two concurrent clicks (StrictMode double-effect,
	// double-tap, retry) serialize on the primary key instead of opening two
	// charges at the gateway. The loser waits for the winner's charge and
	// reuses its QR; a failed claim is marked failed so the next attempt
	// advances to a fresh -rN suffix. A crashed claim stays "processing"
	// (never reusable, never polled by the reconciler) and is skipped the
	// same way.
	for attempt := 0; attempt < 3; attempt++ {
		orderID, reuse, rerr := publicRetryOrderID(c.Context(), db, base, invoice, method, balance)
		if rerr != nil {
			return utils.Fail(c, fiber.StatusInternalServerError, "failed to load gateway transaction", nil)
		}
		if reuse != nil {
			return utils.OK(c, fiber.StatusOK, publicIntentResponse(*reuse))
		}
		now := time.Now()
		claim := &models.GatewayTransaction{
			OrderID: orderID, ProjectSlug: "local", Gateway: gw.Name(), PaymentMethod: method,
			ExternalOrderID: invoice.ID.String(),
			InvoiceID:       &invoice.ID, UserID: &link.UserID, AmountIDR: spec.AmountMinor, AmountDecimal: spec.AmountDecimal,
			Currency: spec.Currency, InvoiceCurrency: strings.ToUpper(strings.TrimSpace(invoice.Currency)),
			InvoiceAmount: spec.InvoiceAmount, UsdToIdr: spec.UsdToIdr,
			Status: publicIntentProcessing, CreatedAt: now, UpdatedAt: now,
		}
		// Claim the order id, adopting a dead claim left by a previous
		// attempt that never reached the provider. A live row owned by a
		// sibling click is joined via wait; anything else advances the
		// loop to a fresh suffix.
		claimed, err := claimPublicOrderID(db, claim)
		if err != nil {
			return utils.Fail(c, fiber.StatusInternalServerError, "failed to store transaction", nil)
		}
		if !claimed {
			if winner := waitForClaim(c.Context(), db, orderID, balance, nil); winner != nil {
				return utils.OK(c, fiber.StatusOK, publicIntentResponse(*winner))
			}
			continue
		}
		req := spec.request(orderID, "", "", method)
		if method == gateway.MethodQRIS {
			req.DirectQRIS = true
		}
		// Set the payer's chosen asset whenever they picked one; providers
		// that ignore it do so inside their own package.
		if payCurrency != "" {
			req.PayCurrency = strings.ToUpper(strings.TrimSpace(payCurrency))
		}
		created, err := gateway.Charge(c.Context(), gw, req)
		if err != nil {
			claim.Status = models.GatewayStatusFailed
			claim.UpdatedAt = time.Now()
			if serr := db.SaveTransaction(claim); serr != nil {
				logger.L().Warn("public gateway intent claim store failed", "order_id", claim.OrderID, "err", serr)
			}
			if errors.Is(err, gateway.ErrChargeBusy) || errors.Is(err, gateway.ErrNotConfigured) {
				return chargeFailure(c, err)
			}
			if errors.Is(err, gateway.ErrAmountBelowMinimum) {
				return utils.Fail(c, fiber.StatusBadRequest, "payment amount is below the gateway minimum", fiber.Map{"code": "amount_below_minimum"})
			}
			if errors.Is(err, gateway.ErrRateLimited) {
				return utils.Fail(c, fiber.StatusTooManyRequests, "payment gateway is rate limited, please retry", fiber.Map{"code": "rate_limited"})
			}
			if errors.Is(err, gateway.ErrUnsupportedPaymentMethod) {
				return utils.Fail(c, fiber.StatusBadRequest, "unsupported payment method", nil)
			}
			if isDuplicateOrderError(err) {
				if winner, werr := db.LatestIntentForBase("local", invoice.ID.String(), method, base); werr == nil && reusableIntent(winner, balance) {
					return utils.OK(c, fiber.StatusOK, publicIntentResponse(winner))
				}
				continue
			}
			logger.L().Warn("public gateway intent failed", "gateway", gw.Name(), "method", method, "err", err)
			return utils.Fail(c, fiber.StatusBadGateway, "failed to create gateway transaction", nil)
		}
		claim.Gateway = gw.Name()
		claim.Status = models.GatewayStatusPending
		claim.ProviderToken = created.Token
		claim.RedirectURL = created.RedirectURL
		claim.PaymentURL = created.PaymentURL
		claim.QRString = created.QRString
		claim.Address = created.Address
		claim.PayAmount = created.RawPayload
		claim.PayCurrency = created.PayCurrency
		claim.ExpiresAt = created.ExpiresAt
		claim.UpdatedAt = time.Now()
		if err := db.SaveTransaction(claim); err != nil {
			logger.L().Warn("public gateway intent store failed", "order_id", orderID, "err", err)
			return utils.Fail(c, fiber.StatusInternalServerError, "failed to store transaction", nil)
		}
		return utils.OK(c, fiber.StatusOK, publicIntentResponse(*claim))
	}
	logger.L().Warn("public gateway intent race exhausted", "method", method, "invoice", invoice.ID.String())
	return utils.Fail(c, fiber.StatusBadGateway, "failed to create gateway transaction", nil)
}

// publicRetryOrderID resolves the order id for one attempt: a still-payable
// intent owned by this base (same method + asset) is returned for reuse,
// otherwise the next retry suffix (-rN) is appended because the provider
// rejects duplicate order ids. The legacy empty method keeps its suffix-less
// id forever. A fresh "processing" claim (a sibling click whose charge is
// still in flight) is waited on instead of
// being suffixed past — suffixing it would open a second charge at the
// gateway for the same user click.
func publicRetryOrderID(ctx context.Context, db database.Queries, base string, invoice models.Invoice, method string, balance decimal.Decimal) (string, *models.GatewayTransaction, error) {
	if method == "" {
		return base, nil, nil
	}
	latest, err := db.LatestIntentForBase("local", invoice.ID.String(), method, base)
	switch {
	case err == nil:
		if latest.Status == publicIntentProcessing && time.Since(latest.CreatedAt) < publicClaimStale {
			if winner := waitForClaim(ctx, db, latest.OrderID, balance, nil); winner != nil {
				return "", winner, nil
			}
		}
		if isDeadClaim(latest) {
			return latest.OrderID, nil, nil
		}
		if reusableIntent(latest, balance) {
			return "", &latest, nil
		}
		n, cerr := db.CountIntentsForBase("local", invoice.ID.String(), method, base)
		if cerr != nil {
			return "", nil, cerr
		}
		return base + "-r" + strconv.FormatInt(n, 10), nil, nil
	case errors.Is(err, sql.ErrNoRows):
		return base, nil, nil
	default:
		return "", nil, err
	}
}

// isDuplicateOrderError reports a provider-side duplicate order id rejection
// (the provider refuses to recharge an order id it already holds).
func isDuplicateOrderError(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate") || strings.Contains(msg, "already used") || strings.Contains(msg, "order_id")
}

// routePublicGateway resolves the provider for a public charge: an explicit
// method routes across configured providers, an empty method keeps the
// default provider for backward compatibility. The allow closure applies the
// owner's per-provider method allowlist so a vetoed provider is skipped for
// that method while other providers stay untouched.
func routePublicGateway(method string, allow func(provider, method string) bool) (gateway.Gateway, error) {
	if method == "" {
		return gateway.Get(gateway.DefaultProvider())
	}
	return gateway.Route("", method, allow)
}

// publicIntentSuffix keeps distinct methods from colliding on one order id,
// while an empty method preserves the legacy token-only suffix. Crypto
// intents append the pay currency so switching assets opens a fresh charge
// instead of reusing the first asset's deposit address.
func publicIntentSuffix(token, method, payCurrency string) string {
	if method == "" {
		return token[:8]
	}
	suffix := token[:8] + "-" + sanitizeExternal(method)
	if method == gateway.MethodCrypto && strings.TrimSpace(payCurrency) != "" {
		suffix += "-" + sanitizeExternal(strings.ToLower(strings.TrimSpace(payCurrency)))
	}
	return suffix
}
