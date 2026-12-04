package inventory

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestLedger() *Ledger {
	return NewLedger([]string{"1A", "1B", "1C", "2A", "2B", "2C"})
}

func hold(order string, seq int64, seats ...string) Command {
	return Command{OrderID: order, Seq: seq, Kind: CmdHold, Seats: seats}
}

func owner(l *Ledger, seat string) (SeatStatus, string) {
	s := l.Seats[seat]
	return s.Status, s.OrderID
}

func TestHoldAndChangeSelection(t *testing.T) {
	l := newTestLedger()

	require.Equal(t, Result{Outcome: OutcomeOK}, l.Apply(hold("o1", 1, "1A", "1B")))
	st, who := owner(l, "1A")
	assert.Equal(t, SeatHeld, st)
	assert.Equal(t, "o1", who)

	// Changing the selection frees seats that were dropped and keeps the others.
	require.Equal(t, OutcomeOK, l.Apply(hold("o1", 2, "1B", "1C")).Outcome)
	st, _ = owner(l, "1A")
	assert.Equal(t, SeatAvailable, st)
	_, who = owner(l, "1B")
	assert.Equal(t, "o1", who)
	_, who = owner(l, "1C")
	assert.Equal(t, "o1", who)
}

func TestConflictIsAllOrNothing(t *testing.T) {
	l := newTestLedger()
	l.Apply(hold("o1", 1, "1A"))
	l.Apply(hold("o2", 1, "2A"))

	// o2 asks for one free seat and one of o1's seats: nothing changes for anyone.
	res := l.Apply(hold("o2", 2, "1B", "1A"))
	assert.Equal(t, Result{Outcome: OutcomeConflict, Seats: []string{"1A"}}, res)

	_, who := owner(l, "1A")
	assert.Equal(t, "o1", who)
	st, _ := owner(l, "1B")
	assert.Equal(t, SeatAvailable, st, "free seat in a rejected request must not be held")
	_, who = owner(l, "2A")
	assert.Equal(t, "o2", who, "o2's previous hold must be kept after a rejected change")
}

func TestInvalidSeats(t *testing.T) {
	l := newTestLedger()
	assert.Equal(t, Result{Outcome: OutcomeInvalid, Seats: []string{"9Z"}}, l.Apply(hold("o1", 1, "1A", "9Z")))
	assert.Equal(t, OutcomeInvalid, l.Apply(hold("o1", 2)).Outcome)
	st, _ := owner(l, "1A")
	assert.Equal(t, SeatAvailable, st)
}

func TestDuplicateReturnsStoredResult(t *testing.T) {
	l := newTestLedger()
	l.Apply(hold("o1", 1, "1A"))

	first := l.Apply(hold("o2", 1, "1A"))
	require.Equal(t, OutcomeConflict, first.Outcome)

	// The seat becomes free, then o2's original command is delivered again.
	// Re-evaluating it would now succeed; the duplicate must get the original answer.
	l.Apply(Command{OrderID: "o1", Seq: 2, Kind: CmdRelease})
	assert.Equal(t, first, l.Apply(hold("o2", 1, "1A")))
	st, _ := owner(l, "1A")
	assert.Equal(t, SeatAvailable, st, "a duplicate must not change state")

	// A duplicate of a successful command is also answered from the record.
	require.Equal(t, OutcomeOK, l.Apply(hold("o3", 1, "1B")).Outcome)
	assert.Equal(t, OutcomeOK, l.Apply(hold("o3", 1, "1B")).Outcome)
}

func TestStaleCommandCannotOverwriteNewerState(t *testing.T) {
	l := newTestLedger()
	l.Apply(hold("o1", 1, "1A"))
	l.Apply(hold("o1", 2, "2B"))

	// A late attempt of command 1 arrives after command 2 was applied.
	assert.Equal(t, Result{Outcome: OutcomeStale}, l.Apply(hold("o1", 1, "1A")))
	st, _ := owner(l, "1A")
	assert.Equal(t, SeatAvailable, st)
	_, who := owner(l, "2B")
	assert.Equal(t, "o1", who)
}

func TestReleasedOrderCannotHoldAgain(t *testing.T) {
	l := newTestLedger()
	l.Apply(hold("o1", 1, "1A", "1B"))
	require.Equal(t, OutcomeOK, l.Apply(Command{OrderID: "o1", Seq: 2, Kind: CmdRelease}).Outcome)

	st, _ := owner(l, "1A")
	assert.Equal(t, SeatAvailable, st)
	assert.Equal(t, OutcomeClosed, l.Apply(hold("o1", 3, "1A")).Outcome)
	st, _ = owner(l, "1A")
	assert.Equal(t, SeatAvailable, st)
}

func TestBook(t *testing.T) {
	l := newTestLedger()
	l.Apply(hold("o1", 1, "1B", "1A"))

	res := l.Apply(Command{OrderID: "o1", Seq: 2, Kind: CmdBook})
	assert.Equal(t, Result{Outcome: OutcomeOK, Seats: []string{"1A", "1B"}}, res)
	st, who := owner(l, "1A")
	assert.Equal(t, SeatBooked, st)
	assert.Equal(t, "o1", who)

	// Booked seats cannot be taken, and the booked order cannot hold again.
	assert.Equal(t, OutcomeConflict, l.Apply(hold("o2", 1, "1A")).Outcome)
	assert.Equal(t, OutcomeClosed, l.Apply(hold("o1", 3, "2A")).Outcome)
	// A late release cannot undo a booking.
	l.Apply(Command{OrderID: "o1", Seq: 4, Kind: CmdRelease})
	st, _ = owner(l, "1A")
	assert.Equal(t, SeatBooked, st)
}

func TestBookWithNoHoldsIsInvalid(t *testing.T) {
	l := newTestLedger()
	assert.Equal(t, OutcomeInvalid, l.Apply(Command{OrderID: "o1", Seq: 1, Kind: CmdBook}).Outcome)
}
