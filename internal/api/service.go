package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"

	"flightbooking/internal/inventory"
	"flightbooking/internal/order"
)

// Errors returned by Service and mapped to HTTP status codes by the handlers.
var (
	ErrNotFound = errors.New("not found")
	// ErrUnavailable means Temporal or the worker did not answer in time.
	// Reads (queries) need a running worker.
	ErrUnavailable = errors.New("temporarily unavailable")
)

// ConflictError means some requested seats belong to other orders.
type ConflictError struct{ Seats []string }

func (e *ConflictError) Error() string { return fmt.Sprintf("seats not available: %v", e.Seats) }

// StateError means the order is not in a state that allows the operation.
type StateError struct{ Msg string }

func (e *StateError) Error() string { return e.Msg }

// InputError means the request itself is invalid.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

// Service is what the HTTP handlers need from the booking backend.
type Service interface {
	SeatMap(ctx context.Context, flightID string) (map[string]inventory.Seat, error)
	CreateOrder(ctx context.Context, flightID string) (order.Snapshot, error)
	GetOrder(ctx context.Context, orderID string) (order.Snapshot, error)
	SetSeats(ctx context.Context, orderID string, seats []string) (order.Snapshot, error)
	SubmitPayment(ctx context.Context, orderID, code string) (order.Snapshot, error)
}

// TemporalService implements Service with a Temporal client.
type TemporalService struct {
	Client       client.Client
	TaskQueue    string
	HoldDuration time.Duration
}

func (s *TemporalService) SeatMap(ctx context.Context, flightID string) (map[string]inventory.Seat, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	seats, err := inventory.SeatMap(ctx, s.Client, flightID)
	return seats, translateRead(err)
}

func (s *TemporalService) CreateOrder(ctx context.Context, flightID string) (order.Snapshot, error) {
	in := order.Input{OrderID: uuid.NewString(), FlightID: flightID, HoldDuration: s.HoldDuration}
	_, err := s.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                    order.WorkflowID(in.OrderID),
		TaskQueue:             s.TaskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, order.OrderWorkflow, in)
	if err != nil {
		return order.Snapshot{}, err
	}
	return order.Snapshot{OrderID: in.OrderID, FlightID: flightID, Status: order.StatusPending, Seats: []string{}}, nil
}

func (s *TemporalService) GetOrder(ctx context.Context, orderID string) (order.Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	v, err := s.Client.QueryWorkflow(ctx, order.WorkflowID(orderID), "", order.QueryStatus)
	if err != nil {
		return order.Snapshot{}, translateRead(err)
	}
	var snap order.Snapshot
	err = v.Get(&snap)
	return snap, err
}

func (s *TemporalService) SetSeats(ctx context.Context, orderID string, seats []string) (order.Snapshot, error) {
	return s.update(ctx, orderID, order.UpdateSetSeats, seats)
}

func (s *TemporalService) SubmitPayment(ctx context.Context, orderID, code string) (order.Snapshot, error) {
	return s.update(ctx, orderID, order.UpdateSubmitPayment, code)
}

func (s *TemporalService) update(ctx context.Context, orderID, name string, arg any) (order.Snapshot, error) {
	handle, err := s.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   order.WorkflowID(orderID),
		UpdateName:   name,
		Args:         []any{arg},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err == nil {
		var snap order.Snapshot
		if err = handle.Get(ctx, &snap); err == nil {
			return snap, nil
		}
	}
	err = translate(err)
	if errors.Is(err, ErrNotFound) {
		// Updates cannot reach a finished workflow, but its status is still
		// readable. Tell the caller the order is closed rather than missing.
		if snap, qerr := s.GetOrder(ctx, orderID); qerr == nil {
			return snap, &StateError{Msg: "the order is already " + string(snap.Status)}
		}
	}
	return order.Snapshot{}, err
}

// readTimeout bounds a query. A query needs a running worker; without one it
// would otherwise wait for the server's own, much longer, timeout.
const readTimeout = 5 * time.Second

// translateRead treats a query that got no answer as "temporarily unavailable".
func translateRead(err error) error {
	var deadline *serviceerror.DeadlineExceeded
	var unavailable *serviceerror.Unavailable
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &deadline) || errors.As(err, &unavailable) {
		return ErrUnavailable
	}
	return translate(err)
}

// translate maps Temporal errors to the service's error types.
func translate(err error) error {
	if err == nil {
		return nil
	}
	var notFound *serviceerror.NotFound
	if errors.As(err, &notFound) {
		return ErrNotFound
	}
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		switch appErr.Type() {
		case order.ErrSeatConflict:
			var seats []string
			_ = appErr.Details(&seats)
			return &ConflictError{Seats: seats}
		case order.ErrInvalidState:
			return &StateError{Msg: appErr.Message()}
		case order.ErrInvalidSeats, order.ErrInvalidCode:
			return &InputError{Msg: appErr.Message()}
		}
	}
	return err
}
