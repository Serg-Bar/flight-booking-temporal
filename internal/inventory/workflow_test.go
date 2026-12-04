package inventory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// sendUpdate sends one command through the test environment. The result is
// delivered asynchronously, so it is written to *out by the completion callback.
func sendUpdate(t *testing.T, env *testsuite.TestWorkflowEnvironment, cmd Command, out *Result) {
	t.Helper()
	env.UpdateWorkflow(UpdateApply, "", &testsuite.TestUpdateCallback{
		OnAccept: func() {},
		OnReject: func(err error) { t.Errorf("update rejected: %v", err) },
		OnComplete: func(v any, err error) {
			assert.NoError(t, err)
			*out = v.(Result)
		},
	}, cmd)
}

func TestFlightWorkflowContinuesAsNewWithState(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()

	var r1, r2, r3 Result
	env.RegisterDelayedCallback(func() {
		sendUpdate(t, env, hold("o1", 1, "1A"), &r1)
		sendUpdate(t, env, hold("o2", 1, "1A"), &r2)
		sendUpdate(t, env, hold("o2", 2, "1B"), &r3) // third command: budget reached
	}, time.Second)

	env.ExecuteWorkflow(FlightWorkflow, FlightState{
		FlightID:     "F1",
		Ledger:       NewLedger([]string{"1A", "1B"}),
		UpdateBudget: 3,
	})

	require.True(t, env.IsWorkflowCompleted())
	assert.Equal(t, OutcomeOK, r1.Outcome)
	assert.Equal(t, OutcomeConflict, r2.Outcome)
	assert.Equal(t, OutcomeOK, r3.Outcome)

	err := env.GetWorkflowError()
	var can *workflow.ContinueAsNewError
	require.ErrorAs(t, err, &can, "workflow must continue as new once the budget is used")

	// The next run receives the full ledger, including duplicate records.
	var next FlightState
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(can.Input, &next))
	assert.Equal(t, Seat{Status: SeatHeld, OrderID: "o1"}, next.Ledger.Seats["1A"])
	assert.Equal(t, Seat{Status: SeatHeld, OrderID: "o2"}, next.Ledger.Seats["1B"])
	assert.Equal(t, int64(2), next.Ledger.Orders["o2"].LastSeq)
	assert.Equal(t, 3, next.UpdateBudget)
}

func TestFlightWorkflowRejectsMalformedCommand(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()

	rejected := false
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateApply, "", &testsuite.TestUpdateCallback{
			OnAccept:   func() { t.Fatal("malformed command must be rejected") },
			OnReject:   func(error) { rejected = true },
			OnComplete: func(any, error) {},
		}, Command{OrderID: "o1", Seq: 0, Kind: CmdHold, Seats: []string{"1A"}})
		env.CancelWorkflow()
	}, time.Second)

	env.ExecuteWorkflow(FlightWorkflow, FlightState{FlightID: "F1", Ledger: NewLedger([]string{"1A"}), UpdateBudget: 10})
	assert.True(t, rejected)
}
