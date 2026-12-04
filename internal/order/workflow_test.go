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

// setSeats sends a seat change based on the given order version.
func (h *harness) setSeats(res *Snapshot, err *error, version int64, seats ...string) {
	h.update(UpdateSetSeats, res, err, seats, version)
}

// update sends an update and records its outcome in *res and *err.
func (h *harness) update(name string, res *Snapshot, err *error, args ...any) {
	h.env.UpdateWorkflow(name, "", &testsuite.TestUpdateCallback{
		OnAccept: func() {},
		OnReject: func(e error) { *err = e },
		OnComplete: func(v any, e error) {
			*err = e
			if s, ok := v.(Snapshot); ok {
				*res = s
			}
		},
	}, args...)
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

	h.at(time.Minute, func() { h.setSeats(&seatsRes, &seatsErr, 0, "1B", "1A") })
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

	h.at(10*time.Minute, func() { h.setSeats(&res, &err, 0, "1A") })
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
	assert.Empty(t, final.Seats, "an expired order no longer reports the seats it gave back")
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

	h.at(1*time.Minute, func() { h.setSeats(&r1, &e1, 0, "1A") })
	h.at(10*time.Minute, func() { h.setSeats(&r2, &e2, 1, "1B") })
	h.at(20*time.Minute, func() { h.setSeats(&r3, &e3, 2, "1B") })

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
	h.at(time.Minute, func() { h.setSeats(&r1, &e1, 0, "1A") })
	h.at(2*time.Minute, func() { h.setSeats(&r2, &e2, 1, "1B", "2A") })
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
	h.at(time.Minute, func() { h.setSeats(&r, &e, 0, "1A") })
	h.at(2*time.Minute, func() { h.update(UpdateSubmitPayment, &r, &e, "12345") })

	final := h.run()

	h.env.AssertExpectations(t) // exactly three attempts
	assert.Equal(t, StatusFailed, final.Status)
	assert.Contains(t, final.FailureReason, "after 3 attempts")
	assert.Empty(t, h.inv.seatsOf(orderID), "failed order must release its seats")
	assert.Empty(t, final.Seats, "a failed order no longer reports the seats it gave back")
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
	h.at(time.Minute, func() { h.setSeats(&r, &e, 0, "1A") })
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
	h.at(time.Minute, func() { h.setSeats(&r, &e, 0, "1A") })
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
		h.at(1*time.Minute, func() { h.setSeats(&r1, &e1, 0, "1A") })                 // deadline 16m
		h.at(15*time.Minute+50*time.Second, func() { h.setSeats(&r2, &e2, 1, "1B") }) // completes 17m50s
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
		h.at(1*time.Minute, func() { h.setSeats(&r1, &e1, 0, "1A") })
		h.at(15*time.Minute+50*time.Second, func() { h.setSeats(&r2, &e2, 1, "2A") })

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
	h.at(time.Minute, func() { h.setSeats(&r1, &e1, 0, "1A") })
	h.at(2*time.Minute, func() { h.update(UpdateSubmitPayment, &r2, &e2, "12345") })
	h.at(2*time.Minute+time.Second, func() {
		h.update(UpdateSubmitPayment, &r3, &e3, "12345") // double-click
		h.setSeats(&r4, &e4, 1, "1B")
	})

	final := h.run()

	require.NoError(t, e2)
	assert.Equal(t, ErrInvalidState, errType(e3))
	assert.Equal(t, ErrInvalidState, errType(e4))
	assert.Equal(t, StatusConfirmed, final.Status)
	assert.Equal(t, []string{"1A"}, final.Seats)
	assert.Equal(t, 1, h.gateway.ChargesCreated())
}

// A payment, a seat change and a second payment arrive while an earlier seat
// change is still waiting on the inventory. All three pass validation, because
// the order still holds seats, and then wait for the mutex. Only the re-check
// under the mutex can stop the seat change or the second payment once a payment
// has been accepted. The in-flight change ends in a conflict, so the order's
// version does not move and the queued seat change is not stale.
func TestRequestsQueuedBehindSeatChange(t *testing.T) {
	h := newHarness(t, slowCommand{seq: 2, d: 30 * time.Second})
	h.inv.ledger.Apply(inventory.Command{OrderID: "other", Seq: 1, Kind: inventory.CmdHold, Seats: []string{"2A"}})

	var r Snapshot
	var first, inFlight, pay1, change, pay2 error
	h.at(time.Minute, func() { h.setSeats(&r, &first, 0, "1A") })
	h.at(2*time.Minute, func() { h.setSeats(&r, &inFlight, 1, "2A") }) // holds the mutex for 30 s
	h.at(2*time.Minute+5*time.Second, func() {
		h.update(UpdateSubmitPayment, &r, &pay1, "12345")
		h.setSeats(&r, &change, 1, "1C")
		h.update(UpdateSubmitPayment, &r, &pay2, "12345")
	})

	final := h.run()

	require.NoError(t, first)
	assert.Equal(t, ErrSeatConflict, errType(inFlight))

	// The mutex does not promise an order among waiters, so assert what must
	// hold in every order: one payment, and no seat change after it.
	accepted := 0
	for _, e := range []error{pay1, pay2} {
		if e == nil {
			accepted++
		} else {
			assert.Equal(t, ErrInvalidState, errType(e))
		}
	}
	assert.Equal(t, 1, accepted, "exactly one payment is accepted")
	assert.Equal(t, StatusConfirmed, final.Status)
	assert.Equal(t, 1, h.gateway.ChargesCreated())

	if change == nil {
		assert.Equal(t, []string{"1C"}, final.Seats, "the change won the mutex before any payment")
	} else {
		assert.Equal(t, ErrInvalidState, errType(change))
		assert.Equal(t, []string{"1A"}, final.Seats)
	}
	booked := map[string]inventory.SeatStatus{}
	for _, id := range final.Seats {
		booked[id] = inventory.SeatBooked
	}
	assert.Equal(t, booked, h.inv.seatsOf(orderID), "the inventory books exactly the seats the order reports")
}

// A request that was issued first but arrives last (a delayed or retried HTTP
// request) must not undo the newer selection or restart its timer.
func TestStaleSeatChangeCannotOverwriteNewerSelection(t *testing.T) {
	h := newHarness(t)
	var r1, r2, late, repeat, after Snapshot
	var e1, e2, lateErr, repeatErr error
	var heldAfter map[string]inventory.SeatStatus

	h.at(1*time.Minute, func() { h.setSeats(&r1, &e1, 0, "1A") })
	h.at(2*time.Minute, func() { h.setSeats(&r2, &e2, 1, "1B") })             // the newer selection
	h.at(10*time.Minute, func() { h.setSeats(&late, &lateErr, 0, "1A") })     // a delayed copy of the first request
	h.at(11*time.Minute, func() { h.setSeats(&repeat, &repeatErr, 1, "1B") }) // a repeat of the request already applied
	h.at(12*time.Minute, func() {
		after = h.query()
		heldAfter = h.inv.seatsOf(orderID)
	})

	h.run()

	require.NoError(t, e1)
	require.NoError(t, e2)
	assert.Equal(t, int64(1), r1.Version)
	assert.Equal(t, int64(2), r2.Version)

	assert.Equal(t, ErrInvalidState, errType(lateErr), "a request based on an older version is rejected")
	require.NoError(t, repeatErr, "repeating the applied selection is a harmless no-op")

	assert.Equal(t, []string{"1B"}, after.Seats)
	assert.Equal(t, int64(2), after.Version)
	assert.WithinDuration(t, start.Add(17*time.Minute), *after.ExpiresAt, 0, "neither late request restarts the timer")
	assert.Equal(t, map[string]inventory.SeatStatus{"1B": inventory.SeatHeld}, heldAfter)
	assert.Len(t, h.inv.commands, 3, "hold, hold, release: the late requests send nothing")
}

// The simulated gateway never fails a charge, so the failed-charge path is
// exercised with a mock: the order must fail and give its seats back.
func TestChargeFailureReleasesSeats(t *testing.T) {
	h := newHarness(t)
	var a *Activities
	h.env.OnActivity(a.ChargePayment, mock.Anything, mock.Anything).
		Return("", temporal.NewNonRetryableApplicationError("gateway unavailable", "ChargeFailed", nil))

	var r Snapshot
	var e error
	h.at(time.Minute, func() { h.setSeats(&r, &e, 0, "1A") })
	h.at(2*time.Minute, func() { h.update(UpdateSubmitPayment, &r, &e, "12345") })

	final := h.run()

	assert.Equal(t, StatusFailed, final.Status)
	assert.Contains(t, final.FailureReason, "could not be charged")
	assert.Empty(t, final.Seats)
	assert.Empty(t, h.inv.seatsOf(orderID), "a failed charge must release the seats")
	for _, c := range h.inv.commands {
		assert.NotEqual(t, inventory.CmdBook, c.Kind, "nothing may be booked without a charge")
	}
}

func TestPaymentRejectedBeforeSeatsOrWithBadCode(t *testing.T) {
	h := newHarness(t)
	var r Snapshot
	var early, bad, empty error
	h.at(time.Minute, func() { h.update(UpdateSubmitPayment, &r, &early, "12345") })
	h.at(2*time.Minute, func() { h.setSeats(&r, new(error), 0, "1A") })
	h.at(3*time.Minute, func() { h.update(UpdateSubmitPayment, &r, &bad, "12a45") })
	h.at(4*time.Minute, func() { h.setSeats(&r, &empty, 1) })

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
