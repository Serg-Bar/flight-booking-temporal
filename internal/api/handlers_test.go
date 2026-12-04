package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flightbooking/internal/inventory"
	"flightbooking/internal/order"
)

const testOrderID = "11111111-2222-3333-4444-555555555555"

// fakeService returns canned answers and records what it was asked.
type fakeService struct {
	seats      map[string]inventory.Seat
	order      order.Snapshot
	err        error // returned by SetSeats and SubmitPayment
	getErr     error // returned by GetOrder
	gotSeats   []string
	gotVersion int64
	paymentHit bool
}

func (f *fakeService) SeatMap(context.Context, string) (map[string]inventory.Seat, error) {
	return f.seats, nil
}
func (f *fakeService) CreateOrder(_ context.Context, flightID string) (order.Snapshot, error) {
	return order.Snapshot{OrderID: testOrderID, FlightID: flightID, Status: order.StatusPending, Seats: []string{}}, nil
}
func (f *fakeService) GetOrder(_ context.Context, id string) (order.Snapshot, error) {
	if id != testOrderID {
		return order.Snapshot{}, ErrNotFound
	}
	return f.order, f.getErr
}
func (f *fakeService) SetSeats(_ context.Context, _ string, seats []string, version int64) (order.Snapshot, error) {
	f.gotSeats = seats
	f.gotVersion = version
	return f.order, f.err
}
func (f *fakeService) SubmitPayment(context.Context, string, string) (order.Snapshot, error) {
	f.paymentHit = true
	return f.order, f.err
}

func do(t *testing.T, svc Service, method, path, body string) (int, map[string]any) {
	t.Helper()
	h := NewHandler(svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]any
	if strings.HasPrefix(strings.TrimSpace(rec.Body.String()), "{") {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	}
	return rec.Code, out
}

func errCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func newFake() *fakeService {
	return &fakeService{order: order.Snapshot{OrderID: testOrderID, FlightID: "FB101", Status: order.StatusSeatsHeld, Seats: []string{"1A"}}}
}

func TestListFlights(t *testing.T) {
	code, _ := do(t, newFake(), "GET", "/api/flights", "")
	assert.Equal(t, http.StatusOK, code)
}

func TestSeatMapHidesOtherOrders(t *testing.T) {
	f := newFake()
	f.seats = map[string]inventory.Seat{
		"1A": {Status: inventory.SeatHeld, OrderID: testOrderID},
		"1B": {Status: inventory.SeatBooked, OrderID: "someone-else"},
	}
	h := NewHandler(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/flights/FB101/seats?orderId="+testOrderID, nil))
	require.Equal(t, http.StatusOK, rec.Code)

	assert.NotContains(t, rec.Body.String(), "someone-else", "other orders' IDs must not leak")
	var seats []seatView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &seats))
	assert.Equal(t, seatView{ID: "1A", Status: inventory.SeatHeld, Mine: true}, seats[0])
	assert.Equal(t, seatView{ID: "1B", Status: inventory.SeatBooked}, seats[1])
	assert.Len(t, seats, 60)

	code, _ := do(t, f, "GET", "/api/flights/NOPE/seats", "")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestCreateOrder(t *testing.T) {
	code, body := do(t, newFake(), "POST", "/api/orders", `{"flightId":"FB101"}`)
	assert.Equal(t, http.StatusCreated, code)
	assert.Equal(t, testOrderID, body["orderId"])
	assert.NotEmpty(t, body["serverTime"])

	code, body = do(t, newFake(), "POST", "/api/orders", `{"flightId":"NOPE"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, "invalid_input", errCode(body))

	code, _ = do(t, newFake(), "POST", "/api/orders", `not json`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
}

func TestGetOrder(t *testing.T) {
	code, body := do(t, newFake(), "GET", "/api/orders/"+testOrderID, "")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "SEATS_HELD", body["status"])

	f := newFake()
	f.getErr = ErrUnavailable
	code, body = do(t, f, "GET", "/api/orders/"+testOrderID, "")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "unavailable", errCode(body))

	code, _ = do(t, newFake(), "GET", "/api/orders/not-a-uuid", "")
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = do(t, newFake(), "GET", "/api/orders/99999999-2222-3333-4444-555555555555", "")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestSetSeatsValidation(t *testing.T) {
	for name, body := range map[string]string{
		"empty":     `{"seats":[]}`,
		"duplicate": `{"seats":["1A","1A"]}`,
		"unknown":   `{"seats":["99Z"]}`,
		"too many":  `{"seats":["1A","1B","1C","1D","1E","1F","2A"]}`,
	} {
		f := newFake()
		code, out := do(t, f, "PUT", "/api/orders/"+testOrderID+"/seats", body)
		assert.Equal(t, http.StatusUnprocessableEntity, code, name)
		assert.Equal(t, "invalid_input", errCode(out), name)
		assert.Nil(t, f.gotSeats, "%s: invalid input must not reach the workflow", name)
	}
}

func TestSetSeatsErrorMapping(t *testing.T) {
	f := newFake()
	code, _ := do(t, f, "PUT", "/api/orders/"+testOrderID+"/seats", `{"seats":["1A","2B"],"version":3}`)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, []string{"1A", "2B"}, f.gotSeats)
	assert.Equal(t, int64(3), f.gotVersion, "the version the client saw reaches the workflow")

	f.err = &ConflictError{Seats: []string{"2B"}}
	code, out := do(t, f, "PUT", "/api/orders/"+testOrderID+"/seats", `{"seats":["2B"]}`)
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "seat_conflict", errCode(out))
	assert.Equal(t, []any{"2B"}, out["error"].(map[string]any)["seats"])

	f.err = &StateError{Msg: "seats can no longer be changed"}
	code, out = do(t, f, "PUT", "/api/orders/"+testOrderID+"/seats", `{"seats":["2B"]}`)
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "invalid_state", errCode(out))

	// What the real service returns for a timed-out update is covered by
	// TestTranslate; this checks how the handler presents it.
	f.err = ErrTimeout
	code, out = do(t, f, "PUT", "/api/orders/"+testOrderID+"/seats", `{"seats":["2B"]}`)
	assert.Equal(t, http.StatusGatewayTimeout, code)
	assert.Equal(t, "timeout", errCode(out))

	f.err = ErrUnavailable
	code, out = do(t, f, "PUT", "/api/orders/"+testOrderID+"/seats", `{"seats":["2B"]}`)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "unavailable", errCode(out))
}

func TestSubmitPayment(t *testing.T) {
	f := newFake()
	code, _ := do(t, f, "POST", "/api/orders/"+testOrderID+"/payment", `{"code":"12a45"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.False(t, f.paymentHit, "a malformed code must not reach the workflow")

	code, _ = do(t, f, "POST", "/api/orders/"+testOrderID+"/payment", `{"code":"12345"}`)
	assert.Equal(t, http.StatusAccepted, code)

	f.err = &StateError{Msg: "payment is already being processed"}
	code, out := do(t, f, "POST", "/api/orders/"+testOrderID+"/payment", `{"code":"12345"}`)
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "payment is already being processed", out["error"].(map[string]any)["message"])

	// A payment that timed out is not reported as failed: its outcome is unknown.
	f.err = ErrTimeout
	code, out = do(t, f, "POST", "/api/orders/"+testOrderID+"/payment", `{"code":"12345"}`)
	assert.Equal(t, http.StatusGatewayTimeout, code)
	assert.Equal(t, "timeout", errCode(out))
	assert.Contains(t, out["error"].(map[string]any)["message"], "may still be applied")
}
