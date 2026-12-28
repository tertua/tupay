package gateway

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/tertua/tupay/pkg/configs"
)

// ErrChargeBusy reports that every provider-charge slot stayed occupied for
// the whole GATEWAY_CHARGE_WAIT_MILLISECONDS window. Callers answer 429 with a
// Retry-After hint; retrying is safe because intent creation is idempotent.
var ErrChargeBusy = errors.New("gateway charge capacity is exhausted")

// chargeGate caps concurrent provider transaction creations per process. A
// burst of payers must not open an unbounded number of outbound provider
// calls: providers rate-limit, and once they do every intent in flight fails
// together. Capacity comes from GATEWAY_MAX_CONCURRENT_CHARGES.
type chargeGate struct {
	mu    sync.Mutex
	slots chan struct{}
	size  int
}

// channel returns the slot pool for size. A different configured capacity is
// applied only while the pool is empty, so a reconfigured value (env reload,
// test) never strands a slot a holder still owns.
func (g *chargeGate) channel(size int) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.slots == nil || (g.size != size && len(g.slots) == 0) {
		g.slots = make(chan struct{}, size)
		g.size = size
	}
	return g.slots
}

// acquire reserves one slot, waiting up to wait for a holder to release it.
// A zero wait fails fast instead of queueing.
func (g *chargeGate) acquire(ctx context.Context, size int, wait time.Duration) (func(), bool) {
	slots := g.channel(size)
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, true
	default:
	}
	if wait <= 0 {
		return nil, false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, true
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

// chargeSlots is the process-wide provider-charge gate; every intent path
// (relay, session, public pay page) shares it, so one payer flood cannot
// starve the others of provider capacity.
var chargeSlots = &chargeGate{}

// Charge runs gw.CreateTransaction behind the process-wide charge gate,
// returning ErrChargeBusy instead of charging when no slot frees up in time.
func Charge(ctx context.Context, gw Gateway, req *CreateTxRequest) (*CreateTxResponse, error) {
	cfg := configs.Get().Gateway
	release, ok := chargeSlots.acquire(ctx, cfg.MaxConcurrentCharges, cfg.ChargeWait())
	if !ok {
		return nil, ErrChargeBusy
	}
	defer release()
	return gw.CreateTransaction(ctx, req)
}
