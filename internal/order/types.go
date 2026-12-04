// Package order implements OrderWorkflow, the workflow that runs one flight
// order end to end: seat hold and timer, payment, booking and confirmation.
package order

import (
	"slices"
	"sort"
	"time"
)

// Status is the order's state. CONFIRMED, FAILED and EXPIRED are terminal.
type Status string

const (
	StatusPending           Status = "PENDING"            // created, no seats yet
	StatusSeatsHeld         Status = "SEATS_HELD"         // seats held, hold timer running
	StatusPaymentProcessing Status = "PAYMENT_PROCESSING" // payment accepted, timer stopped
	StatusConfirmed         Status = "CONFIRMED"
	StatusFailed            Status = "FAILED"
	StatusExpired           Status = "EXPIRED"
)

// Terminal reports whether the status can no longer change.
func (s Status) Terminal() bool {
	return s == StatusConfirmed || s == StatusFailed || s == StatusExpired
}

// Names of the workflow's message handlers.
const (
	UpdateSetSeats      = "setSeats"
	UpdateSubmitPayment = "submitPayment"
	QueryStatus         = "status"
)

// Error types returned by update handlers and validators. The API maps them to
// HTTP status codes.
const (
	ErrSeatConflict = "SeatConflict" // details: the seats that are taken
	ErrInvalidSeats = "InvalidSeats"
	ErrInvalidState = "InvalidState"
	ErrInvalidCode  = "InvalidCode"
)

// Business constants from the assignment.
const (
	MaxSeatsPerOrder      = 6
	PaymentAttempts       = 3
	PaymentAttemptTimeout = 10 * time.Second
)

// WorkflowID returns the workflow ID for an order.
func WorkflowID(orderID string) string { return "order-" + orderID }

// Input starts an OrderWorkflow.
type Input struct {
	OrderID      string        `json:"orderId"`
	FlightID     string        `json:"flightId"`
	HoldDuration time.Duration `json:"holdDuration"`
}

// Snapshot is the order as the user sees it. It never contains the payment code.
type Snapshot struct {
	OrderID  string   `json:"orderId"`
	FlightID string   `json:"flightId"`
	Status   Status   `json:"status"`
	Seats    []string `json:"seats"` // seats the order holds or has booked; empty once released
	// Version counts applied seat changes. A seat change must name the version
	// it was based on, so a delayed or repeated request cannot undo a newer one.
	Version          int64      `json:"version"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"` // set only while seats are held
	FailureReason    string     `json:"failureReason,omitempty"`
	ConfirmationCode string     `json:"confirmationCode,omitempty"`
}

// ValidCode reports whether code is exactly five digits.
func ValidCode(code string) bool {
	if len(code) != 5 {
		return false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// normalizeSeats returns the seats sorted and without duplicates.
func normalizeSeats(seats []string) []string {
	out := slices.Clone(seats)
	sort.Strings(out)
	return slices.Compact(out)
}
