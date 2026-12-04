package order

import (
	"context"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"flightbooking/internal/payment"
)

// Activities are the payment and notification steps of an order.
type Activities struct {
	Gateway *payment.Gateway
}

// ValidatePayment checks the payment code with the gateway. A failure is
// returned as a retryable error so the activity retry policy makes up to three
// attempts. The code is never logged or put in an error message.
func (a *Activities) ValidatePayment(ctx context.Context, orderID, code string) error {
	if err := a.Gateway.Validate(ctx, code); err != nil {
		activity.GetLogger(ctx).Warn("payment validation attempt failed",
			"orderId", orderID, "attempt", activity.GetInfo(ctx).Attempt, "error", err)
		return temporal.NewApplicationError("payment code validation failed", "PaymentDeclined")
	}
	return nil
}

// ChargePayment charges the order. The order ID is the idempotency key, and the
// gateway enforces it, so a retried or concurrent attempt cannot charge twice.
func (a *Activities) ChargePayment(ctx context.Context, orderID string) (string, error) {
	return a.Gateway.Charge(ctx, orderID)
}

// SendConfirmation stands in for an email or SMS notification.
func (a *Activities) SendConfirmation(ctx context.Context, s Snapshot) error {
	activity.GetLogger(ctx).Info("booking confirmed",
		"orderId", s.OrderID, "flightId", s.FlightID, "seats", s.Seats, "confirmationCode", s.ConfirmationCode)
	return nil
}
