// Package inventory owns seat state for each flight.
//
// The rules live in Ledger, a plain Go type with no Temporal dependency, so they
// can be tested directly. FlightWorkflow is a thin durable shell around a Ledger.
package inventory

import (
	"slices"
	"sort"
)

// SeatStatus is the state of a single seat.
type SeatStatus string

const (
	SeatAvailable SeatStatus = "available"
	SeatHeld      SeatStatus = "held"
	SeatBooked    SeatStatus = "booked"
)

// Seat is one seat's state. OrderID is set when the seat is held or booked.
type Seat struct {
	Status  SeatStatus `json:"status"`
	OrderID string     `json:"orderId,omitempty"`
}

// CommandKind names an inventory command.
type CommandKind string

const (
	CmdHold    CommandKind = "hold"    // replace the order's holds with Seats
	CmdRelease CommandKind = "release" // free everything the order holds
	CmdBook    CommandKind = "book"    // turn the order's holds into bookings
)

// Command is sent by an order workflow. Seq increases by one for every new
// command the order sends, and the order sends one command at a time, so a
// given (OrderID, Seq) always identifies the same command.
type Command struct {
	OrderID string      `json:"orderId"`
	Seq     int64       `json:"seq"`
	Kind    CommandKind `json:"kind"`
	Seats   []string    `json:"seats,omitempty"`
}

// Outcome is the result category of a command.
type Outcome string

const (
	OutcomeOK       Outcome = "ok"
	OutcomeConflict Outcome = "conflict" // some seats belong to other orders; Seats lists them
	OutcomeInvalid  Outcome = "invalid"  // unknown or missing seats; Seats lists unknown ones
	OutcomeClosed   Outcome = "closed"   // the order was released or booked and cannot hold again
	OutcomeStale    Outcome = "stale"    // an older command arrived after a newer one; nothing changed
)

// Result is returned for every command and stored for duplicate detection.
type Result struct {
	Outcome Outcome  `json:"outcome"`
	Seats   []string `json:"seats,omitempty"`
}

// OrderRecord is the only per-order state the ledger keeps.
type OrderRecord struct {
	LastSeq    int64  `json:"lastSeq"`
	LastResult Result `json:"lastResult"`
	Closed     bool   `json:"closed"`
}

// Ledger is the seat inventory of one flight. Fields are exported so the whole
// ledger can be passed to the next run on continue-as-new.
type Ledger struct {
	Seats  map[string]Seat        `json:"seats"`
	Orders map[string]OrderRecord `json:"orders"`
}

// NewLedger returns a ledger with every seat available.
func NewLedger(seatIDs []string) *Ledger {
	l := &Ledger{Seats: make(map[string]Seat, len(seatIDs)), Orders: map[string]OrderRecord{}}
	for _, id := range seatIDs {
		l.Seats[id] = Seat{Status: SeatAvailable}
	}
	return l
}

// Apply executes cmd and returns its result. It is safe to call with
// duplicated, retried or reordered commands:
//
//   - Seq lower than the last one seen: stale, nothing changes.
//   - Seq equal to the last one seen: the stored result is returned unchanged,
//     so a duplicate always gets the same answer as the original.
//   - Otherwise the command is applied and its result stored.
func (l *Ledger) Apply(cmd Command) Result {
	rec := l.Orders[cmd.OrderID]
	if cmd.Seq < rec.LastSeq {
		return Result{Outcome: OutcomeStale}
	}
	if cmd.Seq == rec.LastSeq && rec.LastSeq > 0 {
		return rec.LastResult
	}

	var res Result
	switch cmd.Kind {
	case CmdHold:
		if rec.Closed {
			res = Result{Outcome: OutcomeClosed}
		} else {
			res = l.hold(cmd.OrderID, cmd.Seats)
		}
	case CmdRelease:
		l.release(cmd.OrderID)
		rec.Closed = true
		res = Result{Outcome: OutcomeOK}
	case CmdBook:
		res = l.book(cmd.OrderID)
		rec.Closed = true
	default:
		res = Result{Outcome: OutcomeInvalid}
	}

	rec.LastSeq = cmd.Seq
	rec.LastResult = res
	l.Orders[cmd.OrderID] = rec
	return res
}

// hold replaces the order's holds with exactly seats, all or nothing.
func (l *Ledger) hold(orderID string, seats []string) Result {
	if len(seats) == 0 {
		return Result{Outcome: OutcomeInvalid}
	}
	var unknown, conflicts []string
	for _, id := range seats {
		s, ok := l.Seats[id]
		switch {
		case !ok:
			unknown = append(unknown, id)
		case s.Status != SeatAvailable && s.OrderID != orderID:
			conflicts = append(conflicts, id)
		}
	}
	if len(unknown) > 0 {
		return Result{Outcome: OutcomeInvalid, Seats: sorted(unknown)}
	}
	if len(conflicts) > 0 {
		return Result{Outcome: OutcomeConflict, Seats: sorted(conflicts)}
	}

	for id, s := range l.Seats {
		if s.OrderID == orderID && !slices.Contains(seats, id) {
			l.Seats[id] = Seat{Status: SeatAvailable}
		}
	}
	for _, id := range seats {
		l.Seats[id] = Seat{Status: SeatHeld, OrderID: orderID}
	}
	return Result{Outcome: OutcomeOK}
}

func (l *Ledger) release(orderID string) {
	for id, s := range l.Seats {
		if s.Status == SeatHeld && s.OrderID == orderID {
			l.Seats[id] = Seat{Status: SeatAvailable}
		}
	}
}

// book turns the order's holds into bookings and returns the booked seats.
// Booking an order that holds nothing is reported as invalid, which the order
// workflow treats as a bug rather than a business outcome.
func (l *Ledger) book(orderID string) Result {
	var booked []string
	for id, s := range l.Seats {
		if s.Status == SeatHeld && s.OrderID == orderID {
			l.Seats[id] = Seat{Status: SeatBooked, OrderID: orderID}
			booked = append(booked, id)
		}
	}
	if len(booked) == 0 {
		return Result{Outcome: OutcomeInvalid}
	}
	return Result{Outcome: OutcomeOK, Seats: sorted(booked)}
}

// SeatMap returns a copy of the seat states.
func (l *Ledger) SeatMap() map[string]Seat {
	out := make(map[string]Seat, len(l.Seats))
	for id, s := range l.Seats {
		out[id] = s
	}
	return out
}

func sorted(ids []string) []string {
	out := slices.Clone(ids)
	sort.Strings(out)
	return out
}
