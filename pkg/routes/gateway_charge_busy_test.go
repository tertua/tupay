package routes

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// busyFixture boots an app whose Snap endpoint blocks until release is
// closed, and registers a service project against it.
func busyFixture(t *testing.T, app *fiber.App, slug, email string) (apiKey string, entered, release chan struct{}) {
	t.Helper()
	entered = make(chan struct{})
	release = make(chan struct{})
	var once bool
	snap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !once {
			once = true
			close(entered)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"token":"snap-busy","redirect_url":"https://snap.test/busy"}`)
	}))
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		snap.Close()
	})
	t.Setenv("MIDTRANS_SERVER_KEY", "relay-busy-key")
	t.Setenv("MIDTRANS_SNAP_BASE_URL", snap.URL)

	adminCookies := adminSession(t, app, "Busy Admin", email)
	resp := doRequest(t, app, "POST", "/api/admin/gateway/projects",
		`{"slug":"`+slug+`","name":"Busy Shop","webhook_url":"https://busy.example/hook"}`, adminCookies)
	require.Equal(t, 201, resp.StatusCode)
	apiKey = decodeBody(t, resp)["project"].(map[string]interface{})["api_key"].(string)
	require.NotEmpty(t, apiKey)
	resp.Body.Close()
	return apiKey, entered, release
}

// While every provider-charge slot is occupied, a further intent must answer
// 429 with a Retry-After hint instead of opening another provider call (and
// instead of hanging past the wait window). The retry then succeeds.
func TestRelayIntentBusyGateAnswers429(t *testing.T) {
	t.Setenv("GATEWAY_MAX_CONCURRENT_CHARGES", "1")
	t.Setenv("GATEWAY_CHARGE_WAIT_MILLISECONDS", "50")

	app := newTestApp()
	apiKey, entered, release := busyFixture(t, app, "busy-shop", "busy@example.com")

	first := make(chan int, 1)
	go func() {
		headers := map[string]string{"X-Api-Key": apiKey, "Idempotency-Key": "busy-first"}
		resp := doGatewayRequest(t, app, "POST", "/api/gateway/intents",
			`{"external_order_id":"busy_a","amount_idr":32000}`, headers, nil)
		first <- resp.StatusCode
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first charge never reached the provider")
	}

	headers := map[string]string{"X-Api-Key": apiKey, "Idempotency-Key": "busy-second"}
	resp := doGatewayRequest(t, app, "POST", "/api/gateway/intents",
		`{"external_order_id":"busy_b","amount_idr":32000}`, headers, nil)
	status, body, respHeaders := readBody(t, resp)
	require.Equal(t, 429, status, "a saturated charge gate must answer 429")
	assert.NotEmpty(t, respHeaders.Get("Retry-After"), "429 must hint when to retry")
	assert.Contains(t, body["error"].(map[string]interface{})["message"], "busy")

	close(release)
	select {
	case status := <-first:
		require.Equal(t, 201, status, "the charge holding the slot must still succeed")
	case <-time.After(10 * time.Second):
		t.Fatal("first charge never finished")
	}
}
