package api

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"

	"flightbooking/internal/order"
)

// translate is checked against the error values the Temporal SDK really
// returns. A timed-out update is the important one: the SDK reports it with its
// own type, which does not unwrap to context.DeadlineExceeded.
func TestTranslate(t *testing.T) {
	updateTimedOut := client.NewWorkflowUpdateServiceTimeoutOrCanceledError(
		serviceerror.NewDeadlineExceeded("context deadline exceeded"))
	assert.False(t, errors.Is(updateTimedOut, context.DeadlineExceeded),
		"if this starts to hold, the dedicated mapping in translate is no longer needed")

	for name, tc := range map[string]struct {
		in   error
		want error
	}{
		"update timed out":   {updateTimedOut, ErrTimeout},
		"deadline exceeded":  {serviceerror.NewDeadlineExceeded("deadline"), ErrTimeout},
		"context deadline":   {fmt.Errorf("wrapped: %w", context.DeadlineExceeded), ErrTimeout},
		"temporal down":      {serviceerror.NewUnavailable("connection refused"), ErrUnavailable},
		"unknown workflow":   {serviceerror.NewNotFound("workflow not found"), ErrNotFound},
		"no error":           {nil, nil},
		"unrelated error":    {errors.New("boom"), nil}, // passed through unchanged, checked below
		"read: no worker":    {translateRead(context.DeadlineExceeded), ErrUnavailable},
		"read: update error": {translateRead(serviceerror.NewNotFound("x")), ErrNotFound},
		// What the server answers a query once it knows the worker has gone.
		"read: no poller": {translateRead(serviceerror.NewFailedPrecondition(
			"no poller seen for task queue recently, worker may be down")), ErrUnavailable},
	} {
		got := translate(tc.in)
		if name == "unrelated error" {
			assert.Equal(t, tc.in, got, name)
			continue
		}
		assert.Equal(t, tc.want, got, name)
	}
}

func TestTranslateWorkflowErrors(t *testing.T) {
	conflict := temporal.NewApplicationErrorWithOptions("taken", order.ErrSeatConflict,
		temporal.ApplicationErrorOptions{NonRetryable: true, Details: []any{[]string{"2B"}}})
	var c *ConflictError
	assert.ErrorAs(t, translate(conflict), &c)

	var s *StateError
	stale := temporal.NewNonRetryableApplicationError("the seat selection has changed", order.ErrInvalidState, nil)
	if assert.ErrorAs(t, translate(stale), &s) {
		assert.Equal(t, "the seat selection has changed", s.Msg)
	}

	var in *InputError
	assert.ErrorAs(t, translate(temporal.NewNonRetryableApplicationError("bad", order.ErrInvalidCode, nil)), &in)
}
