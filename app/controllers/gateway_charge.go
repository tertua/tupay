package controllers

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/shopspring/decimal"
	"github.com/tertua/tupay/pkg/configs"
	"github.com/tertua/tupay/pkg/utils"
	"github.com/tertua/tupay/platform/gateway"
)

// chargeBusy answers 429 when the provider-charge gate stayed saturated for
// the whole wait window, hinting that window so clients (relay consumers, the
// pay page) retry instead of hammering the provider.
func chargeBusy(c fiber.Ctx) error {
	wait := configs.Get().Gateway.ChargeWait()
	secs := int((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	c.Set("Retry-After", strconv.Itoa(secs))
	return utils.Fail(c, fiber.StatusTooManyRequests, "gateway charge capacity is busy, retry shortly", nil)
}

// chargeFailure maps a failed provider charge onto the shared API contract:
// a saturated gate is a retryable 429, an unconfigured gateway a 501, and
// everything else a provider-side 502.
func chargeFailure(c fiber.Ctx, err error) error {
	if errors.Is(err, gateway.ErrChargeBusy) {
		return chargeBusy(c)
	}
	if errors.Is(err, gateway.ErrNotConfigured) {
		return utils.Fail(c, fiber.StatusNotImplemented, "payment gateway is not configured", nil)
	}
	return utils.Fail(c, fiber.StatusBadGateway, "failed to create gateway transaction", nil)
}

// chargeSpec is the provider-ready amount for one intent, plus the audit data
// needed to settle the source invoice later.
type chargeSpec struct {
	AmountMinor   int64
	AmountDecimal string
	Currency      string
	InvoiceAmount decimal.Decimal
	UsdToIdr      decimal.Decimal
	// EnabledMethods narrows the provider's selectable methods (neutral ids).
	// Empty leaves the provider default untouched.
	EnabledMethods []string
}

// buildCharge converts an invoice-currency balance into the currency the
// routed provider charges, using the owner's manual IDR-per-USD rate. The
// target comes from the provider's ChargeCurrencyProvider capability: a
// provider that only accepts one fiat declares it, and providers without the
// capability charge in the invoice currency. No realtime rates are ever fetched.
// A per-invoice currency choice stays open for later, once the pay page grows a toggle.
func buildCharge(gw gateway.Gateway, invoiceCurrency string, balance, usdToIdr decimal.Decimal) (chargeSpec, error) {
	invoiceCurrency = strings.ToUpper(strings.TrimSpace(invoiceCurrency))
	target := invoiceCurrency
	if declared := gateway.ChargeCurrencyOf(gw); declared != "" {
		target = declared
	}
	converted, err := gateway.Convert(balance, invoiceCurrency, target, usdToIdr)
	if err != nil {
		return chargeSpec{}, err
	}
	spec := chargeSpec{Currency: target, InvoiceAmount: balance}
	if gateway.NeedsConversion(invoiceCurrency, target) {
		spec.UsdToIdr = usdToIdr
	}
	if target == gateway.FiatIDR {
		spec.AmountMinor = converted.Round(0).IntPart()
		spec.AmountDecimal = converted.String()
	} else {
		spec.AmountDecimal = converted.String()
	}
	return spec, nil
}

// request shapes the spec as a gateway creation request.
func (s chargeSpec) request(orderID, email, phone, method string) *gateway.CreateTxRequest {
	return &gateway.CreateTxRequest{
		OrderID:        orderID,
		AmountMinor:    s.AmountMinor,
		AmountDecimal:  s.AmountDecimal,
		Currency:       s.Currency,
		Email:          email,
		Phone:          phone,
		PaymentMethod:  method,
		EnabledMethods: s.EnabledMethods,
	}
}

// chargeAmount is the exact amount the provider charges, as a decimal string:
// IDR providers bill whole rupiah (AmountMinor), others the decimal amount.
func (s chargeSpec) chargeAmount() string {
	if s.Currency == gateway.FiatIDR {
		return decimal.NewFromInt(s.AmountMinor).String()
	}
	return s.AmountDecimal
}
