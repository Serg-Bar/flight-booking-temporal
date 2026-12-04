package order

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"flightbooking/internal/inventory"
)

// Activity options. Inventory commands retry until they get an answer: they are
// safe to repeat, and giving up would leave the order and the flight disagreeing.
var (
	inventoryOptions = workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    10 * time.Second,
			MaximumAttempts:    0, // unlimited
		},
	}
	// Three attempts of at most 10 s each. ScheduleToClose also bounds the time
	// spent waiting for a worker, so "processing" always ends.
	validateOptions = workflow.ActivityOptions{
		StartToCloseTimeout:    PaymentAttemptTimeout,
		ScheduleToCloseTimeout: 45 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    PaymentAttempts,
		},
	}
	chargeOptions = workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5},
	}
	notifyOptions = workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	}
)

// order is the workflow's state.
type order struct {
	in            Input
	status        Status
	seats         []string
	version       int64     // number of applied seat changes
	deadline      time.Time // hold expiry; before any seats, the idle expiry
	code          string
	seq           int64 // last inventory command sequence number
	failureReason string
	confirmation  string
	mu            workflow.Mutex
}

// OrderWorkflow runs one order from creation to a terminal status.
//
// Concurrency: Temporal runs update handlers concurrently with the main loop,
// switching whenever one of them waits, for example on an activity. Every state
// transition therefore follows one rule: take the mutex, re-check the state,
// then act. Validators only reject early; the check under the mutex decides.
func OrderWorkflow(ctx workflow.Context, in Input) (Snapshot, error) {
	o := &order{
		in:       in,
		status:   StatusPending,
		deadline: workflow.Now(ctx).Add(in.HoldDuration),
		mu:       workflow.NewMutex(ctx),
	}

	if err := workflow.SetQueryHandler(ctx, QueryStatus, func() (Snapshot, error) {
		return o.snapshot(), nil
	}); err != nil {
		return Snapshot{}, err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateSetSeats, o.setSeats,
		workflow.UpdateHandlerOptions{Validator: func(ctx workflow.Context, seats []string, version int64) error {
			return o.checkSeatChange(ctx, normalizeSeats(seats), version)
		}}); err != nil {
		return Snapshot{}, err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateSubmitPayment, o.submitPayment,
		workflow.UpdateHandlerOptions{Validator: func(ctx workflow.Context, code string) error {
			return o.checkPayment(ctx, code)
		}}); err != nil {
		return Snapshot{}, err
	}

	// Wait for the deadline, a moved deadline, or an accepted payment.
	for o.status == StatusPending || o.status == StatusSeatsHeld {
		deadline := o.deadline
		if remaining := deadline.Sub(workflow.Now(ctx)); remaining > 0 {
			if _, err := workflow.AwaitWithTimeout(ctx, remaining, func() bool {
				return o.status == StatusPaymentProcessing || !o.deadline.Equal(deadline)
			}); err != nil {
				return o.snapshot(), err
			}
		}
		if o.status == StatusPaymentProcessing || !o.deadline.Equal(deadline) {
			continue
		}
		if err := o.expireIfDue(ctx); err != nil {
			return o.snapshot(), err
		}
	}

	if o.status == StatusPaymentProcessing {
		if err := o.pay(ctx); err != nil {
			return o.snapshot(), err
		}
	}

	// Answer every in-flight update before the workflow closes.
	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return o.snapshot(), err
	}
	return o.snapshot(), nil
}

// setSeats replaces the order's seats. A real change restarts the hold timer.
// version is the order version the request was based on.
func (o *order) setSeats(ctx workflow.Context, seats []string, version int64) (Snapshot, error) {
	seats = normalizeSeats(seats)
	if err := o.mu.Lock(ctx); err != nil {
		return o.snapshot(), err
	}
	defer o.mu.Unlock()

	if err := o.checkSeatChange(ctx, seats, version); err != nil {
		return o.snapshot(), err
	}
	if slices.Equal(seats, o.seats) {
		return o.snapshot(), nil // same seats: no change, timer keeps running
	}

	res, err := o.inventory(ctx, inventory.CmdHold, seats)
	if err != nil {
		return o.snapshot(), err
	}
	switch res.Outcome {
	case inventory.OutcomeOK:
		o.seats = seats
		o.version++
		o.status = StatusSeatsHeld
		o.deadline = workflow.Now(ctx).Add(o.in.HoldDuration)
		return o.snapshot(), nil
	case inventory.OutcomeConflict:
		return o.snapshot(), temporal.NewApplicationErrorWithOptions(
			"some seats are no longer available", ErrSeatConflict,
			temporal.ApplicationErrorOptions{NonRetryable: true, Details: []any{res.Seats}})
	case inventory.OutcomeInvalid:
		return o.snapshot(), temporal.NewNonRetryableApplicationError(
			"unknown seats: "+strings.Join(res.Seats, ", "), ErrInvalidSeats, nil)
	default:
		// stale or closed cannot happen: this order sends one command at a time
		// and only closes itself in a terminal state.
		return o.snapshot(), fmt.Errorf("unexpected inventory outcome %q", res.Outcome)
	}
}

// submitPayment accepts the payment code. The payment itself runs in the main loop.
func (o *order) submitPayment(ctx workflow.Context, code string) (Snapshot, error) {
	if err := o.mu.Lock(ctx); err != nil {
		return o.snapshot(), err
	}
	defer o.mu.Unlock()

	if err := o.checkPayment(ctx, code); err != nil {
		return o.snapshot(), err
	}
	o.status = StatusPaymentProcessing
	o.code = code
	return o.snapshot(), nil
}

func (o *order) checkSeatChange(ctx workflow.Context, seats []string, version int64) error {
	if o.status != StatusPending && o.status != StatusSeatsHeld {
		return stateError("seats can no longer be changed: order is " + string(o.status))
	}
	if !workflow.Now(ctx).Before(o.deadline) {
		return stateError("the order has expired")
	}
	if len(seats) == 0 || len(seats) > MaxSeatsPerOrder {
		return temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("select between 1 and %d seats", MaxSeatsPerOrder), ErrInvalidSeats, nil)
	}
	// A request based on an older version arrived late (a delayed or retried
	// request). Applying it would undo a newer selection and restart the timer.
	// A repeat of the current selection is still accepted as a no-op.
	if version != o.version && !slices.Equal(seats, o.seats) {
		return stateError("the seat selection has changed since this request was made; refresh and try again")
	}
	return nil
}

func (o *order) checkPayment(ctx workflow.Context, code string) error {
	switch {
	case o.status == StatusPending:
		return stateError("select seats before paying")
	case o.status == StatusPaymentProcessing:
		return stateError("payment is already being processed")
	case o.status != StatusSeatsHeld:
		return stateError("the order is already " + string(o.status))
	case !workflow.Now(ctx).Before(o.deadline):
		return stateError("the seat reservation has expired")
	case !ValidCode(code):
		return temporal.NewNonRetryableApplicationError("the payment code must be 5 digits", ErrInvalidCode, nil)
	}
	return nil
}

// expireIfDue expires the order if its deadline has passed. A seat change may be
// in flight and about to move the deadline, so the check happens under the mutex.
func (o *order) expireIfDue(ctx workflow.Context) error {
	if err := o.mu.Lock(ctx); err != nil {
		return err
	}
	defer o.mu.Unlock()

	if (o.status != StatusPending && o.status != StatusSeatsHeld) || workflow.Now(ctx).Before(o.deadline) {
		return nil
	}
	o.status = StatusExpired
	if len(o.seats) == 0 {
		o.failureReason = "The order expired before any seats were selected."
		return nil
	}
	o.failureReason = fmt.Sprintf("Your seat reservation expired after %s and the seats were released.", o.in.HoldDuration)
	o.seats = nil // the order no longer holds them
	_, err := o.inventory(ctx, inventory.CmdRelease, nil)
	return err
}

// pay validates the code, charges once, then books the seats. The seats cannot
// expire or be taken in between: the timer stopped when payment was accepted,
// and only this order can release its holds.
func (o *order) pay(ctx workflow.Context) error {
	var a *Activities

	err := workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, validateOptions),
		a.ValidatePayment, o.in.OrderID, o.code).Get(ctx, nil)
	o.code = ""
	if err != nil {
		workflow.GetLogger(ctx).Warn("payment validation failed", "error", err)
		reason := fmt.Sprintf("Payment could not be validated after %d attempts. Your seats have been released.", PaymentAttempts)
		var timeout *temporal.TimeoutError
		if errors.As(err, &timeout) && timeout.TimeoutType() == enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE {
			// The overall limit ran out, e.g. no worker was available to retry.
			reason = "Payment could not be validated in time. Your seats have been released."
		}
		return o.fail(ctx, reason)
	}

	var chargeID string
	if err := workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, chargeOptions),
		a.ChargePayment, o.in.OrderID).Get(ctx, &chargeID); err != nil {
		workflow.GetLogger(ctx).Error("charge failed", "error", err)
		return o.fail(ctx, "The payment could not be charged. Your seats have been released.")
	}

	res, err := o.inventory(ctx, inventory.CmdBook, nil)
	if err != nil {
		return err
	}
	if res.Outcome != inventory.OutcomeOK {
		// The order held seats and nothing else can release them, so this is a bug.
		return fmt.Errorf("booking a charged order failed: %q (charge %s)", res.Outcome, chargeID)
	}

	o.status = StatusConfirmed
	o.confirmation = confirmationCode(o.in.OrderID)

	// Best effort: the booking is confirmed whether or not the notification is sent.
	if err := workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, notifyOptions),
		a.SendConfirmation, o.snapshot()).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Warn("confirmation not sent", "error", err)
	}
	return nil
}

func (o *order) fail(ctx workflow.Context, reason string) error {
	o.status = StatusFailed
	o.failureReason = reason
	o.seats = nil // the order no longer holds them
	_, err := o.inventory(ctx, inventory.CmdRelease, nil)
	return err
}

// inventory sends the next sequenced command to the flight's inventory workflow.
func (o *order) inventory(ctx workflow.Context, kind inventory.CommandKind, seats []string) (inventory.Result, error) {
	o.seq++
	cmd := inventory.Command{OrderID: o.in.OrderID, Seq: o.seq, Kind: kind, Seats: seats}
	var inv *inventory.Activities
	var res inventory.Result
	err := workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, inventoryOptions),
		inv.ApplyInventoryCommand, o.in.FlightID, cmd).Get(ctx, &res)
	return res, err
}

func (o *order) snapshot() Snapshot {
	s := Snapshot{
		OrderID:          o.in.OrderID,
		FlightID:         o.in.FlightID,
		Status:           o.status,
		Seats:            slices.Clone(o.seats),
		Version:          o.version,
		FailureReason:    o.failureReason,
		ConfirmationCode: o.confirmation,
	}
	if s.Seats == nil {
		s.Seats = []string{}
	}
	if o.status == StatusSeatsHeld {
		d := o.deadline
		s.ExpiresAt = &d
	}
	return s
}

func stateError(msg string) error {
	return temporal.NewNonRetryableApplicationError(msg, ErrInvalidState, nil)
}

// confirmationCode derives a short, deterministic code from the order ID.
func confirmationCode(orderID string) string {
	id := strings.ToUpper(strings.ReplaceAll(orderID, "-", ""))
	if len(id) > 6 {
		id = id[:6]
	}
	return "FB-" + id
}
