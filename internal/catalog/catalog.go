// Package catalog holds the static flight catalogue. Flights are seed data;
// only seat availability is dynamic, and that lives in the inventory package.
package catalog

import (
	"fmt"
	"time"
)

// Flight is a scheduled flight with a fixed seat layout.
type Flight struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Departure time.Time `json:"departure"`
	Rows      int       `json:"rows"`
	Columns   string    `json:"columns"` // seat letters per row, e.g. "ABCDEF"
}

// SeatIDs returns every seat on the flight, e.g. "1A", "1B", ... "10F".
func (f Flight) SeatIDs() []string {
	ids := make([]string, 0, f.Rows*len(f.Columns))
	for row := 1; row <= f.Rows; row++ {
		for _, col := range f.Columns {
			ids = append(ids, fmt.Sprintf("%d%c", row, col))
		}
	}
	return ids
}

// HasSeat reports whether seatID exists on the flight.
func (f Flight) HasSeat(seatID string) bool {
	for _, id := range f.SeatIDs() {
		if id == seatID {
			return true
		}
	}
	return false
}

var flights = []Flight{
	{ID: "FB101", From: "TLV", To: "LHR", Departure: time.Date(2027, 1, 15, 8, 30, 0, 0, time.UTC), Rows: 10, Columns: "ABCDEF"},
	{ID: "FB202", From: "TLV", To: "JFK", Departure: time.Date(2027, 1, 16, 23, 45, 0, 0, time.UTC), Rows: 12, Columns: "ABCDEF"},
	{ID: "FB303", From: "LHR", To: "CDG", Departure: time.Date(2027, 1, 17, 14, 0, 0, 0, time.UTC), Rows: 8, Columns: "ABCD"},
}

// All returns every flight in the catalogue.
func All() []Flight {
	out := make([]Flight, len(flights))
	copy(out, flights)
	return out
}

// Get returns the flight with the given ID.
func Get(id string) (Flight, bool) {
	for _, f := range flights {
		if f.ID == id {
			return f, true
		}
	}
	return Flight{}, false
}
