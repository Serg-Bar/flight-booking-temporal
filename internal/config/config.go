// Package config reads runtime settings from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

// TaskQueue is the single Temporal task queue used by all workflows and activities.
const TaskQueue = "flight-booking"

// Config holds every tunable setting. Defaults follow the assignment.
type Config struct {
	TemporalAddress   string
	TemporalNamespace string
	APIAddr           string

	// HoldDuration is the seat hold timer (assignment: 15 minutes).
	HoldDuration time.Duration
	// PaymentFailureRate is the simulated gateway failure rate (assignment: 15%).
	PaymentFailureRate float64
	// PaymentAlwaysFailCode always fails validation, to demo the failure path.
	PaymentAlwaysFailCode string
	// PaymentLatency is the maximum simulated latency of one validation call.
	PaymentLatency time.Duration
	// FlightUpdateBudget is the number of handled commands after which a flight
	// workflow run continues as new. It is a threshold, not a hard limit: a run
	// can handle a few more, and continues as new earlier if Temporal suggests
	// it. Temporal limits a run to 2,000 Updates.
	FlightUpdateBudget int
}

// Load reads the configuration from the environment.
func Load() (Config, error) {
	c := Config{
		TemporalAddress:       env("TEMPORAL_ADDRESS", "localhost:7233"),
		TemporalNamespace:     env("TEMPORAL_NAMESPACE", "default"),
		APIAddr:               env("API_ADDR", ":8080"),
		PaymentAlwaysFailCode: env("PAYMENT_ALWAYS_FAIL_CODE", "00000"),
	}
	var err error
	if c.HoldDuration, err = time.ParseDuration(env("HOLD_DURATION", "15m")); err != nil {
		return c, fmt.Errorf("HOLD_DURATION: %w", err)
	}
	if c.PaymentLatency, err = time.ParseDuration(env("PAYMENT_LATENCY", "1500ms")); err != nil {
		return c, fmt.Errorf("PAYMENT_LATENCY: %w", err)
	}
	if c.PaymentFailureRate, err = strconv.ParseFloat(env("PAYMENT_FAILURE_RATE", "0.15"), 64); err != nil {
		return c, fmt.Errorf("PAYMENT_FAILURE_RATE: %w", err)
	}
	if c.FlightUpdateBudget, err = strconv.Atoi(env("FLIGHT_UPDATE_BUDGET", "500")); err != nil {
		return c, fmt.Errorf("FLIGHT_UPDATE_BUDGET: %w", err)
	}
	if c.HoldDuration <= 0 || c.FlightUpdateBudget <= 0 || c.PaymentFailureRate < 0 || c.PaymentFailureRate > 1 {
		return c, fmt.Errorf("invalid configuration: %+v", c)
	}
	return c, nil
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}
