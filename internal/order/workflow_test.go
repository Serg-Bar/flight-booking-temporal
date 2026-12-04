package order

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"flightbooking/internal/inventory"
	"flightbooking/internal/payment"
)

const (
	orderID = "11111111-2222-3333-4444-555555555555"
	hold    = 15 * time.Minute
)

var start = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// fakeInventory stands in for the flight workflow: a real Ledger behind a lock.
type fakeInventory struct {
	mu       sync.Mutex
	ledger   *inventory.Ledger
	commands []inventory.Command
}

func newFakeInventory() *fakeInventory {
	return &fakeInventory{ledger: inventory.NewLedger([]string{"1A", "1B", "1C", "2A", "2B", "2C"})}
}

func (f *fakeInventory) apply(_ context.Context, _ string, cmd inventory.Command) (inventory.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, cmd)
	return f.ledger.Apply(cmd), nil
}

// seatsOf returns the seats the fake ledger assigns to an order.
func (f *fakeInventory) seatsOf(order string) map[string]inventory.SeatStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]inventory.SeatStatus{}
	for id, s := range f.ledger.Seats {
		if s.OrderID == order {
			out[id] = s.Status
		}
	}
	return out
}

type harness struct {
	t       *testing.T
	env     *testsuite.TestWorkflowEnvironment
	inv     *fakeInventory
	gateway *payment.Gateway
}

// slowCommand keeps one inventory command "in flight" for d on the workflow clock.
type slowCommand struct {
	seq int64
	d   time.Duration
}

func newHarness(t *testing.T, slow ...slowCommand) *harness {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(start)

	h := &harness{t: t, env: env, inv: newFakeInventory(), gateway: payment.NewGateway(0, "00000", 0, 1)}
	apply := func(ctx context.Context, flightID string, cmd inventory.Command) (inventory.Result, error) {
		return h.inv.apply(ctx, flightID, cmd)
	}

	var inv *inventory.Activities
	env.RegisterActivity(inv)
	// Specific expectations first: testify uses the first one that matches.
	for _, sc := range slow {
		env.OnActivity(inv.ApplyInventoryCommand, mock.Anything, mock.Anything,
			mock.MatchedBy(func(c inventory.Command) bool { return c.OrderID == orderID && c.Seq == sc.seq })).
			After(sc.d).Return(apply)
	}
	env.OnActivity(inv.ApplyInventoryCommand, mock.Anything, mock.Anything, mock.Anything).Return(apply)
	env.RegisterActivity(&Activities{Gateway: h.gateway})
	return h
}

// at schedules fn at the given offset from the workflow start.
func (h *harness) at(offset time.Duration, fn func()) {
	h.env.RegisterDelayedCallback(fn, offset)
}

// update sends an update and records its outcome in *res and *err.
func (h *harness) update(name string, res *Snapshot, err *error, arg any) {
	h.env.UpdateWorkflow(name, "", &testsuite.TestUpdateCallback{
		OnAccept: func() {},
		OnReject: func(e error) { *err = e },
		OnComplete: func(v any, e error) {
			*err = e
			if s, ok := v.(Snapshot); ok {
				*res = s
			}
		},
	}, arg)
}

func (h *harness) query() Snapshot {
	v, err := h.env.QueryWorkflow(QueryStatus)
	require.NoError(h.t, err)
	var s Snapshot
	require.NoError(h.t, v.Get(&s))
	return s
}

func (h *harness) run() Snapshot {
	h.env.ExecuteWorkflow(OrderWorkflow, Input{OrderID: orderID, FlightID: "F1", HoldDuration: hold})
	require.True(h.t, h.env.IsWorkflowCompleted())
	require.NoError(h.t, h.env.GetWorkflowError())
	var s Snapshot
	require.NoError(h.t, h.env.GetWorkflowResult(&s))
	return s
}

func errType(err error) string {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		return appErr.Type()
	}
	return ""
}

func TestHappyPath(t *testing.T) {
	h := newHarness(t)
	var seatsRes, payRes Snapshot
	var seatsErr, payErr error

	h.at(time.Minute, func() { h.update(UpdateSetSeats, &seatsRes, &seatsErr, []string{"1B", "1A"}) })
	h.at(2*time.Minute, func() { h.update(UpdateSubmitPayment, &payRes, &payErr, "12345") })

	final := h.run()

	require.NoError(t, seatsErr)
	assert.Equal(t, StatusSeatsHeld, seatsRes.Status)
	assert.Equal(t, []string{"1A", "1B"}, seatsRes.Seats)
	require.NoError(t, payErr)
	assert.Equal(t, StatusPaymentProcessing, payRes.Status)

	assert.Equal(t, StatusConfirmed, final.Status)
	assert.Equal(t, "FB-111111", final.ConfirmationCode)
	assert.Nil(t, final.ExpiresAt)
	assert.Equal(t, map[string]inventory.SeatStatus{"1A": inventory.SeatBooked, "1B": inventory.SeatBooked}, h.inv.seatsOf(orderID))
	assert.Equal(t, 1, h.gateway.ChargesCreated())
}

func TestTimerStartsAtFirstSeatSelection(t *testing.T) {
	h := newHarness(t)
	var res Snapshot
	var err error
	var before Snapshot

	h.at(10*time.Minute, func() { h.update(UpdateSetSeats, &res, &err, []string{"1A"}) })
	// The 15-minute hold runs from the selection at 10m, so the order lives past 15m.
	h.at(24*time.Minute+59*time.Second, func() { before = h.query() })

	final := h.run()

	require.NoError(t, err)
	require.NotNil(t, res.ExpiresAt)
	assert.WithinDuration(t, start.Add(25*time.Minute), *res.ExpiresAt, 0)
	assert.Equal(t, StatusSeatsHeld, before.Status)
	assert.Equal(t, StatusExpired, final.Status)
	assert.WithinDuration(t, start.Add(25*time.Minute), h.env.Now(), 0, "expires 15 minutes after the selection")
	assert.Empty(t, h.inv.seatsOf(orderID), "expired order must release its seats")
}

func TestOrderWithoutSeatsExpires(t *testing.T) {
	h := newHarness(t)
	final := h.run()

	assert.Equal(t, StatusExpired, final.Status)
	assert.Contains(t, final.FailureReason, "before any seats")
	assert.WithinDuration(t, start.Add(hold), h.env.Now(), 0)
	assert.Empty(t, h.inv.commands, "no inventory command is needed")
}

func TestSeatChangeRestartsTimerButSameSeatsDoNot(t *testing.T) {
	h := newHarness(t)
	var r1, r2, r3 Snapshot
	var e1, e2, e3 error

	h.at(1*time.Minute, func() { h.update(UpdateSetSeats, &r1, &e1, []string{"1A"}) })
	h.at(10*time.Minute, func() { h.update(UpdateSetSeats, &r2, &e2, []string{"1B"}) })
	h.at(20*time.Minute, func() { h.update(UpdateSetSeats, &r3, &e3, []string{"1B"}) })

	final := h.run()

	require.NoError(t, e1)
	require.NoError(t, e2)
	require.NoError(t, e3)
	assert.WithinDuration(t, start.Add(16*time.Minute), *r1.ExpiresAt, 0)
	assert.WithinDuration(t, start.Add(25*time.Minute), *r2.ExpiresAt, 0, "a real change restarts the timer")
	assert.WithinDuration(t, start.Add(25*time.Minute), *r3.ExpiresAt, 0, "the same seats do not restart it")
	assert.Equal(t, StatusExpired, final.Status)
	assert.WithinDuration(t, start.Add(25*time.Minute), h.env.Now(), 0)
	assert.Len(t, h.inv.commands, 3, "hold, hold, release: the repeated selection sends nothing")
}

func TestSeatConflictKeepsPreviousSelection(t *testing.T) {
	h := newHarness(t)
	h.inv.ledger.Apply(inventory.Command{OrderID: "other", Seq: 1, Kind: inventory.CmdHold, Seats: []string{"2A"}})

	var r1, r2 Snapshot
	var e1, e2 error
	var during Snapshot
	h.at(time.Minute, func() { h.update(UpdateSetSeats, &r1, &e1, []string{"1A"}) })
	h.at(2*time.Minute, func() { h.update(UpdateSetSeats, &r2, &e2, []string{"1B", "2A"}) })
	h.at(3*time.Minute, func() { during = h.query() })

	h.run()

	require.NoError(t, e1)
	assert.Equal(t, ErrSeatConflict, errType(e2))
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, e2, &appErr)
	var taken []string
	require.NoError(t, appErr.Details(&taken))
	assert.Equal(t, []string{"2A"}, taken)

	assert.Equal(t, []string{"1A"}, during.Seats)
	assert.WithinDuration(t, start.Add(16*time.Minute), *during.ExpiresAt, 0, "a rejected change does not restart the timer")
}

func TestPaymentFailsAfterThreeAttempts(t *testing.T) {
	h := newHarness(t)
	var a *Activities
	h.env.OnActivity(a.ValidatePayment, mock.Anything, mock.Anything, mock.Anything).
		Return(temporal.NewApplicationError("declined", "PaymentDeclined")).Times(3)

	var r Snapshot
	var e error
	h.at(time.Minute, func() { h.update(UpdateSetSeats, &r, &e, []string{"1A"}) })
	h.at(2*time.Minute, func() { h.update(UpdateSubmitPayment, &r, &e, "12345") })

	final := h.run()

	h.env.AssertExpectations(t) // exactly three attempts
	assert.Equal(t, StatusFailed, final.Status)
	assert.Contains(t, final.FailureReason, "after 3 attempts")
	assert.Empty(t, h.inv.seatsOf(orderID), "failed order must release its seats")
	assert.Equal(t, 0, h.gateway.ChargesCreated())
}

func TestPaymentSucceedsOnRetry(t *testing.T) {
	h := newHarness(t)
	var a *Activities
	h.env.OnActivity(a.ValidatePayment, mock.Anything, mock.Anything, mock.Anything).
		Return(temporal.NewApplicationError("declined", "PaymentDeclined")).Once()
	h.env.OnActivity(a.ValidatePayment, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

	var r Snapshot
	var e error
	h.at(time.Minute, func() { h.update(UpdateSetSeats, &r, &e, []string{"1A"}) })
	h.at(2*time.Minute, func() { h.update(UpdateSubmitPayment, &r, &e, "12345") })

	final := h.run()

	h.env.AssertExpectations(t)
	assert.Equal(t, StatusConfirmed, final.Status)
	assert.Equal(t, 1, h.gateway.ChargesCreated())
}

func TestAlwaysFailCodeFailsTheOrder(t *testing.T) {
	h := newHarness(t) // real gateway, configured to fail "00000"
	var r Snapshot
	var e error
	h.at(time.Minute, func() { h.update(UpdateSetSeats, &r, &e, []string{"1A"}) })
	h.at(2*time.Minute, func() { h.update(UpdateSubmitPayment, &r, &e, "00000") })

	final := h.run()
	assert.Equal(t, StatusFailed, final.Status)
	assert.Equal(t, 0, h.gateway.ChargesCreated())
}

// The hold timer fires while a seat change is waiting on the inventory. Without
// the mutex, expiry would release the old seats and the in-flight hold would
// then re-hold the new ones for a dead order.
func TestTimerFiresWhileSeatChangeInFlight(t *testing.T) {
	t.Run("change succeeds: order stays alive with the new seats", func(t *testing.T) {
		h := newHarness(t, slowCommand{seq: 2, d: 2 * time.Minute}) // the second hold takes 2 minutes

		var r1, r2 Snapshot
		var e1, e2 error
		var mid Snapshot
		h.at(1*time.Minute, func() { h.update(UpdateSetSeats, &r1, &e1, []string{"1A"}) })                 // deadline 16m
		h.at(15*time.Minute+50*time.Second, func() { h.update(UpdateSetSeats, &r2, &e2, []string{"1B"}) }) // completes 17m50s
		h.at(20*time.Minute, func() { mid = h.query() })

		final := h.run()

		require.NoError(t, e2)
		assert.Equal(t, StatusSeatsHeld, mid.Status, "expiry must wait for the in-flight change")
		assert.Equal(t, []string{"1B"}, mid.Seats)
		assert.WithinDuration(t, start.Add(32*time.Minute+50*time.Second), *mid.ExpiresAt, 0)
		assert.Equal(t, StatusExpired, final.Status)
		assert.Empty(t, h.inv.seatsOf(orderID), "no seat may stay held after expiry")
	})

	t.Run("change conflicts: order expires and releases its seats", func(t *testing.T) {
		h := newHarness(t, slowCommand{seq: 2, d: 2 * time.Minute})
		h.inv.ledger.Apply(inventory.Command{OrderID: "other", Seq: 1, Kind: inventory.CmdHold, Seats: []string{"2A"}})

		var r1, r2 Snapshot
		var e1, e2 error
		h.at(1*time.Minute, func() { h.update(UpdateSetSeats, &r1, &e1, []string{"1A"}) })
		h.at(15*time.Minute+50*time.Second, func() { h.update(UpdateSetSeats, &r2, &e2, []string{"2A"}) })

		final := h.run()

		assert.Equal(t, ErrSeatConflict, errType(e2))
		assert.Equal(t, StatusExpired, final.Status)
		assert.WithinDuration(t, start.Add(17*time.Minute+50*time.Second), h.env.Now(), 0, "expiry happens once the change resolves")
		assert.Empty(t, h.inv.seatsOf(orderID))
	})
}

func TestNoSeatChangeOrSecondPaymentDuringPayment(t *testing.T) {
	h := newHarness(t)
	var a *Activities
	h.env.OnActivity(a.ValidatePayment, mock.Anything, mock.Anything, mock.Anything).After(5 * time.Second).Return(nil)

	var r1, r2, r3, r4 Snapshot
	var e1, e2, e3, e4 error
	h.at(time.Minute, func() { h.update(UpdateSetSeats, &r1, &e1, []string{"1A"}) })
	h.at(2*time.Minute, func() { h.update(UpdateSubmitPayment, &r2, &e2, "12345") })
	h.at(2*time.Minute+time.Second, func() {
		h.update(UpdateSubmitPayment, &r3, &e3, "12345") // double-click
		h.update(UpdateSetSeats, &r4, &e4, []string{"1B"})
	})

	final := h.run()

	require.NoError(t, e2)
	assert.Equal(t, ErrInvalidState, errType(e3))
	assert.Equal(t, ErrInvalidState, errType(e4))
	assert.Equal(t, StatusConfirmed, final.Status)
	assert.Equal(t, []string{"1A"}, final.Seats)
	assert.Equal(t, 1, h.gateway.ChargesCreated())
}

func TestPaymentRejectedBeforeSeatsOrWithBadCode(t *testing.T) {
	h := newHarness(t)
	var r Snapshot
	var early, bad, empty error
	h.at(time.Minute, func() { h.update(UpdateSubmitPayment, &r, &early, "12345") })
	h.at(2*time.Minute, func() { h.update(UpdateSetSeats, &r, new(error), []string{"1A"}) })
	h.at(3*time.Minute, func() { h.update(UpdateSubmitPayment, &r, &bad, "12a45") })
	h.at(4*time.Minute, func() { h.update(UpdateSetSeats, &r, &empty, []string{}) })

	final := h.run()

	assert.Equal(t, ErrInvalidState, errType(early))
	assert.Equal(t, ErrInvalidCode, errType(bad))
	assert.Equal(t, ErrInvalidSeats, errType(empty))
	assert.Equal(t, StatusExpired, final.Status)
}

func TestValidCode(t *testing.T) {
	for code, want := range map[string]bool{"12345": true, "00000": true, "1234": false, "123456": false, "12a45": false, "": false} {
		assert.Equal(t, want, ValidCode(code), code)
	}
}
