package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A saturated gate refuses a slot instead of queueing when the wait is zero.
func TestChargeGateRejectsWhenFull(t *testing.T) {
	g := &chargeGate{}
	release, ok := g.acquire(context.Background(), 1, 0)
	require.True(t, ok)

	_, ok = g.acquire(context.Background(), 1, 0)
	assert.False(t, ok, "capacity 1 must not hand out a second slot")

	release()
	second, ok := g.acquire(context.Background(), 1, 0)
	require.True(t, ok, "a released slot must be reusable")
	second()
}

// A caller waits for a slot that frees up inside the wait window.
func TestChargeGateWaitsForFreeSlot(t *testing.T) {
	g := &chargeGate{}
	release, ok := g.acquire(context.Background(), 1, 0)
	require.True(t, ok)
	go func() {
		time.Sleep(40 * time.Millisecond)
		release()
	}()

	second, ok := g.acquire(context.Background(), 1, time.Second)
	require.True(t, ok, "waiting caller must take the slot once it frees")
	second()
}

// A caller gives up after the wait window instead of blocking forever.
func TestChargeGateGivesUpAfterWait(t *testing.T) {
	g := &chargeGate{}
	release, ok := g.acquire(context.Background(), 1, 0)
	require.True(t, ok)
	defer release()

	start := time.Now()
	_, ok = g.acquire(context.Background(), 1, 30*time.Millisecond)
	assert.False(t, ok, "no slot frees within the window")
	assert.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond)
}

// A cancelled request stops waiting immediately (the payer is gone).
func TestChargeGateStopsOnCancelledContext(t *testing.T) {
	g := &chargeGate{}
	release, ok := g.acquire(context.Background(), 1, 0)
	require.True(t, ok)
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, ok = g.acquire(ctx, 1, 10*time.Second)
	assert.False(t, ok)
	assert.Less(t, time.Since(start), time.Second, "ctx cancellation must not wait for the window")
}

// A configured capacity change applies once the pool is idle, so a live
// holder never loses its slot.
func TestChargeGateAppliesNewCapacityWhenIdle(t *testing.T) {
	g := &chargeGate{}
	first, ok := g.acquire(context.Background(), 1, 0)
	require.True(t, ok)

	// While a slot is held the old pool stays live: capacity 2 must not appear.
	_, ok = g.acquire(context.Background(), 2, 0)
	assert.False(t, ok, "capacity change must wait for the pool to drain")

	first()
	a, ok := g.acquire(context.Background(), 2, 0)
	require.True(t, ok)
	b, ok := g.acquire(context.Background(), 2, 0)
	require.True(t, ok, "drained pool adopts the new capacity")
	a()
	b()
}

// Charge surfaces ErrChargeBusy without reaching the provider when the
// process-wide gate is full, and charges normally once a slot frees.
func TestChargeRespectsBusyGate(t *testing.T) {
	t.Setenv("GATEWAY_MAX_CONCURRENT_CHARGES", "1")
	t.Setenv("GATEWAY_CHARGE_WAIT_MILLISECONDS", "50")

	release, ok := chargeSlots.acquire(context.Background(), 1, 0)
	require.True(t, ok)

	start := time.Now()
	_, err := Charge(context.Background(), stubGateway{name: "stub-busy"}, &CreateTxRequest{OrderID: "busy-1"})
	assert.ErrorIs(t, err, ErrChargeBusy, "a full gate must not reach the provider")
	assert.Less(t, time.Since(start), time.Second, "busy must answer after the configured wait, not block")

	release()
	resp, err := Charge(context.Background(), stubGateway{name: "stub-busy"}, &CreateTxRequest{OrderID: "busy-2"})
	require.NoError(t, err)
	assert.Equal(t, "https://pay.example/busy-2", resp.PaymentURL)
}
