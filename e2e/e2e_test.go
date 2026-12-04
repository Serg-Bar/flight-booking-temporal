//go:build e2e

// Package e2e runs the API, worker and workflows against a real Temporal dev
// server started by the test. Run with: go test -tags e2e ./e2e/
// It needs the `temporal` CLI on PATH.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"

	"flightbooking/internal/api"
	"flightbooking/internal/app"
	"flightbooking/internal/inventory"
	"flightbooking/internal/order"
	"flightbooking/internal/payment"
)

const (
	taskQueue = "e2e"
	// A tiny budget makes the flight workflows continue-as-new many times
	// during the tests, so state hand-over is exercised under load.
	updateBudget = 5
)

var (
	temporalClient client.Client
	apiURL         string
	gateway        *payment.Gateway
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	path, err := exec.LookPath("temporal")
	if err != nil {
		log.Error("the temporal CLI is required for e2e tests", "error", err)
		return 1
	}
	ctx := context.Background()
	srv, err := testsuite.StartDevServer(ctx, testsuite.DevServerOptions{
		ExistingPath:  path,
		LogLevel:      "error",
		ClientOptions: &client.Options{Logger: tlog.NewStructuredLogger(log)},
	})
	if err != nil {
		log.Error("start dev server", "error", err)
		return 1
	}
	defer func() { _ = srv.Stop() }()
	temporalClient = srv.Client()

	gateway = payment.NewGateway(0, "00000", 50*time.Millisecond, 1)
	w := app.NewWorker(temporalClient, taskQueue, gateway)
	if err := w.Start(); err != nil {
		log.Error("start worker", "error", err)
		return 1
	}
	defer w.Stop()
	if err := app.StartFlights(ctx, temporalClient, taskQueue, updateBudget); err != nil {
		log.Error("start flights", "error", err)
		return 1
	}

	svc := &api.TemporalService{Client: temporalClient, TaskQueue: taskQueue, HoldDuration: 15 * time.Minute}
	httpSrv := httptest.NewServer(api.NewHandler(svc, log))
	defer httpSrv.Close()
	apiURL = httpSrv.URL

	return m.Run()
}

type orderJSON struct {
	OrderID          string     `json:"orderId"`
	Status           string     `json:"status"`
	Seats            []string   `json:"seats"`
	ExpiresAt        *time.Time `json:"expiresAt"`
	FailureReason    string     `json:"failureReason"`
	ConfirmationCode string     `json:"confirmationCode"`
	Error            struct {
		Code  string   `json:"code"`
		Seats []string `json:"seats"`
	} `json:"error"`
}

func call(t *testing.T, method, path string, body any) (int, orderJSON) {
	t.Helper()
	var buf io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		buf = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, apiURL+path, buf)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	var out orderJSON
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func createOrder(t *testing.T, flightID string) string {
	t.Helper()
	code, o := call(t, "POST", "/api/orders", map[string]string{"flightId": flightID})
	require.Equal(t, http.StatusCreated, code)
	return o.OrderID
}

func waitForTerminal(t *testing.T, orderID string, within time.Duration) orderJSON {
	t.Helper()
	var last orderJSON
	require.Eventually(t, func() bool {
		_, last = call(t, "GET", "/api/orders/"+orderID, nil)
		return last.Status == "CONFIRMED" || last.Status == "FAILED" || last.Status == "EXPIRED"
	}, within, 200*time.Millisecond)
	return last
}

func seatStatus(t *testing.T, flightID, seat string) inventory.Seat {
	t.Helper()
	seats, err := inventory.SeatMap(context.Background(), temporalClient, flightID)
	require.NoError(t, err)
	return seats[seat]
}

func TestHappyPathThroughHTTP(t *testing.T) {
	id := createOrder(t, "FB101")

	code, o := call(t, "PUT", "/api/orders/"+id+"/seats", map[string]any{"seats": []string{"1A", "1B"}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "SEATS_HELD", o.Status)
	require.NotNil(t, o.ExpiresAt)
	assert.WithinDuration(t, time.Now().Add(15*time.Minute), *o.ExpiresAt, 30*time.Second)

	code, o = call(t, "POST", "/api/orders/"+id+"/payment", map[string]string{"code": "12345"})
	require.Equal(t, http.StatusAccepted, code)
	assert.Equal(t, "PAYMENT_PROCESSING", o.Status)

	// A second submission is rejected; the order is charged once.
	code, o = call(t, "POST", "/api/orders/"+id+"/payment", map[string]string{"code": "12345"})
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "invalid_state", o.Error.Code)

	final := waitForTerminal(t, id, 20*time.Second)
	assert.Equal(t, "CONFIRMED", final.Status)
	assert.NotEmpty(t, final.ConfirmationCode)
	assert.Equal(t, inventory.Seat{Status: inventory.SeatBooked, OrderID: id}, seatStatus(t, "FB101", "1A"))

	// The order is closed: further changes are refused, but its status is readable.
	code, o = call(t, "PUT", "/api/orders/"+id+"/seats", map[string]any{"seats": []string{"2A"}})
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "invalid_state", o.Error.Code)
}

func TestFailedPaymentReleasesSeats(t *testing.T) {
	id := createOrder(t, "FB101")
	code, _ := call(t, "PUT", "/api/orders/"+id+"/seats", map[string]any{"seats": []string{"3C"}})
	require.Equal(t, http.StatusOK, code)

	// "00000" always fails: three attempts with backoff, then the order fails.
	code, _ = call(t, "POST", "/api/orders/"+id+"/payment", map[string]string{"code": "00000"})
	require.Equal(t, http.StatusAccepted, code)

	final := waitForTerminal(t, id, 30*time.Second)
	assert.Equal(t, "FAILED", final.Status)
	assert.Contains(t, final.FailureReason, "3 attempts")
	assert.Equal(t, inventory.SeatAvailable, seatStatus(t, "FB101", "3C").Status)
}

// Many orders race for one seat. Exactly one may win. The flight workflow
// continues-as-new several times during the race (budget of 5 commands).
func TestSeatRace(t *testing.T) {
	const racers = 20
	ids := make([]string, racers)
	for i := range ids {
		ids[i] = createOrder(t, "FB202")
	}

	var ok, conflict atomic.Int32
	took := make([]time.Duration, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			began := time.Now()
			code, o := call(t, "PUT", "/api/orders/"+id+"/seats", map[string]any{"seats": []string{"7C", "7D"}})
			took[i] = time.Since(began)
			switch {
			case code == http.StatusOK:
				ok.Add(1)
			case code == http.StatusConflict && o.Error.Code == "seat_conflict":
				conflict.Add(1)
			default:
				t.Errorf("unexpected response %d %+v", code, o.Error)
			}
		}()
	}
	close(start)
	wg.Wait()
	t.Logf("slowest seat request during the race: %s", slices.Max(took))

	assert.Equal(t, int32(1), ok.Load(), "exactly one order may hold the seats")
	assert.Equal(t, int32(racers-1), conflict.Load())

	// The winner is the only holder, and every loser still holds nothing.
	winner := seatStatus(t, "FB202", "7C").OrderID
	assert.Contains(t, ids, winner)
	assert.Equal(t, winner, seatStatus(t, "FB202", "7D").OrderID)
	for _, id := range ids {
		_, o := call(t, "GET", "/api/orders/"+id, nil)
		if id == winner {
			assert.Equal(t, "SEATS_HELD", o.Status)
		} else {
			assert.Equal(t, "PENDING", o.Status)
			assert.Empty(t, o.Seats)
		}
	}

	// The flight workflow handed its state over between runs during the race.
	assert.Eventually(t, func() bool {
		res, err := temporalClient.ListWorkflow(context.Background(), &workflowservice.ListWorkflowExecutionsRequest{
			Query: "WorkflowId = '" + inventory.WorkflowID("FB202") + "'",
		})
		return err == nil && len(res.Executions) >= 4
	}, 10*time.Second, 250*time.Millisecond, "20 commands with a budget of 5 should produce several runs")
}

// The 10-second limit applies to each attempt, and a timed-out attempt counts
// as one of the three. This needs a real server: the test environment does not
// enforce activity timeouts on the workflow clock. Takes about 35 seconds.
func TestPaymentAttemptTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("slow: three real 10-second timeouts")
	}
	const queue = "e2e-timeout"
	var attempts atomic.Int32

	// A worker whose payment validation never answers in time.
	acts := &order.Activities{Gateway: payment.NewGateway(0, "", 0, 1)}
	w := worker.New(temporalClient, queue, worker.Options{})
	w.RegisterWorkflow(order.OrderWorkflow)
	w.RegisterActivity(&inventory.Activities{Client: temporalClient})
	w.RegisterActivityWithOptions(func(ctx context.Context, _, _ string) error {
		attempts.Add(1)
		<-ctx.Done() // hangs until the 10-second StartToClose deadline
		return ctx.Err()
	}, activity.RegisterOptions{Name: "ValidatePayment"})
	w.RegisterActivityWithOptions(acts.ChargePayment, activity.RegisterOptions{Name: "ChargePayment"})
	w.RegisterActivityWithOptions(acts.SendConfirmation, activity.RegisterOptions{Name: "SendConfirmation"})
	require.NoError(t, w.Start())
	defer w.Stop()

	svc := &api.TemporalService{Client: temporalClient, TaskQueue: queue, HoldDuration: 15 * time.Minute}
	ctx := context.Background()
	o, err := svc.CreateOrder(ctx, "FB303")
	require.NoError(t, err)
	_, err = svc.SetSeats(ctx, o.OrderID, []string{"8D"})
	require.NoError(t, err)

	began := time.Now()
	_, err = svc.SubmitPayment(ctx, o.OrderID, "12345")
	require.NoError(t, err)

	var final order.Snapshot
	require.Eventually(t, func() bool {
		final, err = svc.GetOrder(ctx, o.OrderID)
		return err == nil && final.Status.Terminal()
	}, 60*time.Second, 500*time.Millisecond)
	took := time.Since(began)

	assert.Equal(t, order.StatusFailed, final.Status)
	assert.Contains(t, final.FailureReason, "after 3 attempts")
	assert.Equal(t, int32(3), attempts.Load(), "three attempts, each ended by the 10-second timeout")
	assert.Greater(t, took, 30*time.Second)
	assert.Less(t, took, 45*time.Second, "bounded by the payment's overall limit")
	assert.Equal(t, inventory.SeatAvailable, seatStatus(t, "FB303", "8D").Status)
}
