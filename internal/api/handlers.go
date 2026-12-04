// Package api is the REST layer: input validation, error mapping, JSON.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"

	"flightbooking/internal/catalog"
	"flightbooking/internal/inventory"
	"flightbooking/internal/order"
)

// updateTimeout bounds how long a request waits for a workflow update.
// A seat change waits on the inventory, which is normally milliseconds.
const updateTimeout = 15 * time.Second

// Handler serves the REST API.
type Handler struct {
	svc Service
	log *slog.Logger
	now func() time.Time
}

// NewHandler returns the API's http.Handler.
func NewHandler(svc Service, log *slog.Logger) http.Handler {
	h := &Handler{svc: svc, log: log, now: time.Now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/flights", h.listFlights)
	mux.HandleFunc("GET /api/flights/{id}/seats", h.seatMap)
	mux.HandleFunc("POST /api/orders", h.createOrder)
	mux.HandleFunc("GET /api/orders/{id}", h.getOrder)
	mux.HandleFunc("PUT /api/orders/{id}/seats", h.setSeats)
	mux.HandleFunc("POST /api/orders/{id}/payment", h.submitPayment)
	return mux
}

// orderResponse adds the server time so the browser can correct for clock skew.
type orderResponse struct {
	order.Snapshot
	ServerTime time.Time `json:"serverTime"`
}

// seatView hides which order holds a seat: order IDs are access tokens.
type seatView struct {
	ID     string               `json:"id"`
	Status inventory.SeatStatus `json:"status"`
	Mine   bool                 `json:"mine,omitempty"`
}

type errorBody struct {
	Error struct {
		Code    string   `json:"code"`
		Message string   `json:"message"`
		Seats   []string `json:"seats,omitempty"`
	} `json:"error"`
}

func (h *Handler) listFlights(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, catalog.All())
}

func (h *Handler) seatMap(w http.ResponseWriter, r *http.Request) {
	flight, ok := catalog.Get(r.PathValue("id"))
	if !ok {
		h.writeError(w, ErrNotFound)
		return
	}
	seats, err := h.svc.SeatMap(r.Context(), flight.ID)
	if err != nil {
		h.writeError(w, err)
		return
	}
	mine := r.URL.Query().Get("orderId")
	out := make([]seatView, 0, len(seats))
	for _, id := range flight.SeatIDs() {
		s := seats[id]
		out = append(out, seatView{ID: id, Status: s.Status, Mine: mine != "" && s.OrderID == mine})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FlightID string `json:"flightId"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	if _, ok := catalog.Get(req.FlightID); !ok {
		h.writeError(w, &InputError{Msg: "unknown flight"})
		return
	}
	snap, err := h.svc.CreateOrder(r.Context(), req.FlightID)
	if err != nil {
		h.writeError(w, err)
		return
	}
	h.writeOrder(w, http.StatusCreated, snap)
}

func (h *Handler) getOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := h.orderID(w, r)
	if !ok {
		return
	}
	snap, err := h.svc.GetOrder(r.Context(), id)
	if err != nil {
		h.writeError(w, err)
		return
	}
	h.writeOrder(w, http.StatusOK, snap)
}

func (h *Handler) setSeats(w http.ResponseWriter, r *http.Request) {
	id, ok := h.orderID(w, r)
	if !ok {
		return
	}
	var req struct {
		Seats []string `json:"seats"`
		// Version is the order version the client last saw (0 for a new order).
		// A request based on an older version is rejected, so a delayed or
		// repeated request cannot overwrite a newer selection.
		Version int64 `json:"version"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	snap, err := h.svc.GetOrder(r.Context(), id)
	if err != nil {
		h.writeError(w, err)
		return
	}
	if err := validateSeats(snap.FlightID, req.Seats); err != nil {
		h.writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), updateTimeout)
	defer cancel()
	snap, err = h.svc.SetSeats(ctx, id, req.Seats, req.Version)
	if err != nil {
		h.writeError(w, err)
		return
	}
	h.writeOrder(w, http.StatusOK, snap)
}

func (h *Handler) submitPayment(w http.ResponseWriter, r *http.Request) {
	id, ok := h.orderID(w, r)
	if !ok {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if !h.decode(w, r, &req) {
		return
	}
	if !order.ValidCode(req.Code) {
		h.writeError(w, &InputError{Msg: "the payment code must be 5 digits"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), updateTimeout)
	defer cancel()
	snap, err := h.svc.SubmitPayment(ctx, id, req.Code)
	if err != nil {
		h.writeError(w, err)
		return
	}
	h.writeOrder(w, http.StatusAccepted, snap)
}

func validateSeats(flightID string, seats []string) error {
	flight, ok := catalog.Get(flightID)
	if !ok {
		return ErrNotFound
	}
	if len(seats) == 0 || len(seats) > order.MaxSeatsPerOrder {
		return &InputError{Msg: fmt.Sprintf("select between 1 and %d seats", order.MaxSeatsPerOrder)}
	}
	sorted := slices.Clone(seats)
	sort.Strings(sorted)
	if len(slices.Compact(sorted)) != len(seats) {
		return &InputError{Msg: "duplicate seats"}
	}
	for _, s := range seats {
		if !flight.HasSeat(s) {
			return &InputError{Msg: "unknown seat " + s}
		}
	}
	return nil
}

// orderID reads and checks the order ID. Only UUIDs are valid, so arbitrary
// strings never reach Temporal as workflow IDs.
func (h *Handler) orderID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		h.writeError(w, ErrNotFound)
		return "", false
	}
	return id, true
}

func (h *Handler) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		h.writeError(w, &InputError{Msg: "invalid JSON body"})
		return false
	}
	return true
}

func (h *Handler) writeOrder(w http.ResponseWriter, status int, s order.Snapshot) {
	writeJSON(w, status, orderResponse{Snapshot: s, ServerTime: h.now().UTC()})
}

func (h *Handler) writeError(w http.ResponseWriter, err error) {
	var body errorBody
	status := http.StatusInternalServerError
	var conflict *ConflictError
	var state *StateError
	var input *InputError
	switch {
	case errors.Is(err, ErrNotFound):
		status, body.Error.Code, body.Error.Message = http.StatusNotFound, "not_found", "not found"
	case errors.Is(err, ErrUnavailable):
		status, body.Error.Code, body.Error.Message = http.StatusServiceUnavailable, "unavailable", "the booking service is temporarily unavailable; please retry"
	case errors.As(err, &conflict):
		status, body.Error.Code, body.Error.Message = http.StatusConflict, "seat_conflict", "some seats are no longer available"
		body.Error.Seats = conflict.Seats
	case errors.As(err, &state):
		status, body.Error.Code, body.Error.Message = http.StatusConflict, "invalid_state", state.Msg
	case errors.As(err, &input):
		status, body.Error.Code, body.Error.Message = http.StatusUnprocessableEntity, "invalid_input", input.Msg
	case errors.Is(err, ErrTimeout):
		// Not a failure: the change may still be applied. The client must read the order.
		status, body.Error.Code, body.Error.Message = http.StatusGatewayTimeout, "timeout", "the request timed out and may still be applied; check the order status"
	default:
		h.log.Error("request failed", "error", err)
		body.Error.Code, body.Error.Message = "internal", "internal error"
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
