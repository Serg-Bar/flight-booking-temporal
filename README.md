# Flight Booking System — Temporal

A flight seat reservation and payment system: a Go REST API and a Go Temporal worker behind a React and TypeScript app, running against `temporal server start-dev`. A user picks a flight, selects seats and pays with a 5-digit code.

## Requirements and implementation

| Requirement | Implementation |
|---|---|
| Go REST API, Go workers, Temporal dev server, web app | `cmd/api`, `cmd/worker`, `make temporal`, React app in `web` |
| One workflow for the entire order | `OrderWorkflow`, one per order |
| 15-minute seat hold, restarted on change, released on expiry | `setSeats` Update and a workflow timer |
| 5-digit code: 10 s timeout, 3 attempts, 15% failure, clear failure message | `ValidatePayment` retry policy and a simulated gateway; `FAILED` with a reason |
| Live order status and seat timer | Adaptive polling and a countdown from the server's `expiresAt` |
| Seat inventory inside the system | `FlightWorkflow`, one entity workflow per flight |
| Graceful failure handling | Distinct errors and page states for conflicts, expiry, failed payments and unknown outcomes |

## Architecture

```mermaid
flowchart TB
    web["React web app<br/>Adaptive polling, local countdown"]
    api["Go REST API<br/>Stateless, Temporal client"]

    subgraph temporal["Temporal dev server: durable state and task orchestration"]
        svc["Temporal service<br/>Event history, timers and retries"]
        db[("SQLite file<br/>Workflow event histories")]
        tq[["Task Queue: flight-booking<br/>Workflow and Activity tasks"]]
        svc --- db
        svc --> tq
    end

    subgraph worker["Go worker process: executes workflows and activities"]
        subgraph wf["Workflows: orchestration and state"]
            order["OrderWorkflow: one per order<br/>Owns status, seats, version and hold timer"]
            flight["FlightWorkflow: one per flight<br/>Owns seat inventory through Ledger"]
        end

        subgraph act["Activities: I/O and non-deterministic operations"]
            inv["ApplyInventoryCommand"]
            pay["ValidatePayment<br/>ChargePayment"]
            conf["SendConfirmation<br/>Simulated email or SMS"]
        end

        gw["Simulated payment gateway<br/>Non-durable worker memory<br/>Represents an external provider"]
    end

    web <-->|"HTTP REST /api"| api
    api <-->|"Start Workflow, Update, Query"| svc
    worker <-->|"Long polling / task delivery"| tq
    worker -->|"Task results and workflow commands"| svc

    order -.->|"Schedules activity"| inv
    order -.->|"Schedules activity"| pay
    order -.->|"Schedules activity"| conf
    inv -.->|"Update via Temporal Client"| flight
    pay -->|"Validate and charge"| gw

    classDef orchestration fill:#dbeafe,stroke:#1d4ed8,color:#111827
    classDef execution fill:#dcfce7,stroke:#15803d,color:#111827
    classDef storage fill:#f3f4f6,stroke:#4b5563,color:#111827
    classDef external fill:#ffedd5,stroke:#c2410c,color:#111827

    class order,flight orchestration
    class inv,pay,conf execution
    class svc,db,tq storage
    class gw external
```

Solid arrows are runtime calls; dotted arrows are orchestration.

## Setup and configuration

Prerequisites: Go 1.26+, the [Temporal CLI](https://docs.temporal.io/cli) and Node 20.19+ or 22.12+. Run each command in its own terminal:

```bash
make temporal   # Temporal dev server on :7233, UI on http://localhost:8233
make worker     # starts the flight inventory workflows, then processes tasks
make api        # REST API on :8080
make web        # web app on http://localhost:5173 (proxies /api to :8080)
```

Open http://localhost:5173. The Temporal UI shows each `order-<id>` and `flight-<id>` workflow.

| Variable | Default | Used by | Purpose |
|---|---|---|---|
| `HOLD_DURATION` | `15m` | api | Seat hold timer |
| `PAYMENT_FAILURE_RATE` | `0.15` | worker | Simulated validation failure rate |
| `PAYMENT_ALWAYS_FAIL_CODE` | `00000` | worker | Code that always fails |
| `PAYMENT_LATENCY` | `1500ms` | worker | Maximum simulated validation latency |
| `FLIGHT_UPDATE_BUDGET` | `500` | worker | Threshold, not a hard limit, of commands per flight workflow run before continue-as-new; read when the flight workflow starts |
| `TEMPORAL_ADDRESS` | `localhost:7233` | both | Temporal frontend |
| `TEMPORAL_NAMESPACE` | `default` | both | Temporal namespace |
| `API_ADDR` | `:8080` | api | API listen address |

## Application screenshots

Seats with a cross (booked) or a clock ("temporarily unavailable") belong to other orders.

| Seats reserved, timer running | Booking confirmed |
|---|---|
| ![Seats reserved](docs/screenshots/03-seats-reserved-countdown.png) | ![Booking confirmed](docs/screenshots/05-booking-confirmed.png) |
| **Payment failed** (code `00000`) | **Reservation expired** (`HOLD_DURATION=30s`) |
| ![Payment failed](docs/screenshots/06-payment-failed.png) | ![Reservation expired](docs/screenshots/07-reservation-expired.png) |

A confirmed order in the Temporal UI, with its Updates, activities and timers:

![Temporal UI timeline of an OrderWorkflow](docs/screenshots/09-temporal-order-workflow.png)

More: [flight selection](docs/screenshots/01-flight-selection.png) · [seat map](docs/screenshots/02-seat-map.png) · [payment processing](docs/screenshots/04-payment-processing.png) · [seat conflict](docs/screenshots/08-seat-conflict.png)

## REST API

| Method & path | Purpose | Responses |
|---|---|---|
| `GET /api/flights` | Flight catalogue | 200 |
| `GET /api/flights/{id}/seats?orderId=` | Seat map; `mine` marks the caller's seats | 200, 404, 503 |
| `POST /api/orders` `{flightId}` | Create an order | 201, 422 |
| `GET /api/orders/{id}` | Order with `version`, `expiresAt`, `serverTime` | 200, 404, 503 |
| `PUT /api/orders/{id}/seats` `{seats, version}` | Replace the selection (1–6 seats) | 200, 409, 422, 503, 504 |
| `POST /api/orders/{id}/payment` `{code}` | Submit the code; payment runs in the background | 202, 409, 422, 503, 504 |

Statuses: `PENDING` → `SEATS_HELD` → `PAYMENT_PROCESSING` → `CONFIRMED` / `FAILED`, or `EXPIRED`.

- **409 `seat_conflict`:** a seat belongs to another order; the response lists it and the previous selection stays.
- **409 `invalid_state`:** the order has moved on, or the request's `version` is stale.
- **503 `unavailable`:** Temporal or the worker did not answer.
- **504 `timeout`:** outcome unknown, not failure; the change may still apply. The page polls until the status settles.

## Key architecture decisions

- **Temporal as the only durable state store.** Order and inventory state live in workflow histories, so no separate application database is required.
- **Entity workflows.** One `OrderWorkflow` per order and one `FlightWorkflow` per flight. An order reaches its flight through an activity that sends an Update and retries until answered. A successful payment runs Validate → Charge → Book → Confirm.
- **Single-writer inventory.** The flight's Update handler never blocks and a hold is all-or-nothing, so seat commands apply one at a time, which prevents double booking.
- **Workflow mutex.** The timer, seat changes and payment take one `workflow.Mutex`, re-check the state, then act. Accepting a payment stops the timer and refuses later changes.
- **Idempotency.** Inventory commands carry a per-order sequence number: a repeat returns the stored result and an older one changes nothing, also across continue-as-new. The order `version` refuses stale browser requests, and the order ID is the charge idempotency key.
- **Failure handling.** Expiry, three failed validations, the 45 s validation limit and a failed charge all release the seats.
- **Continue-as-new.** A flight workflow hands its ledger to a new run after `FLIGHT_UPDATE_BUDGET` commands, or earlier if Temporal suggests it, to stay under 2,000 Updates per run.
- **Adaptive polling.** Normal intervals, not guaranteed latency: 5 s before payment, 1 s during payment or after an unknown outcome. Polling stops at a terminal status, except that after failure or expiry the seat map refreshes until this order's holds disappear.

## Testing and verification

```bash
make test   # Go vet, Go tests with -race, frontend tests and type-check
make e2e    # end-to-end against a real dev server (~45 s)
```

- **Current:** 38 Go tests, 24 frontend tests and 6 end-to-end tests pass, also from a fresh clone.
- **Earlier, not repeated since:** before the later frontend changes, the end-to-end suite passed 19 of 19 runs and the seat-race test 240 of 240, and eight deliberate bugs were each caught by a test. The Go code has changed only in comments since.
- **Key coverage:** a timer firing during a seat change; payments queued behind a seat change; 20 concurrent requests for the same seats leaving one holder across a continue-as-new; three real 10 s validation timeouts; a payment applied once after a worker outage.
- **Manual, observed:** after a worker crash during payment, the order completed when the worker returned within 45 s, and failed with seats released and no charge when it returned later. Orders and timers survived a Temporal restart.
- **Not tested:** several workers, React components, more than 20 simultaneous requests per flight.

## Debugging investigation

Under 20 simultaneous requests for one flight, the flight workflow sometimes stalled for 7 s to more than 90 s and requests timed out; no run double-booked or double-charged. The Go SDK's default workflow-task pollers sat on the sticky queue while the flight's task waited on the normal one. One worker option in [`internal/app/app.go`](internal/app/app.go) gives each queue its own poller: the [minimal reproduction](e2e/repro/stall_test.go) went from 18 stalls in 1,440 bursts to 0, and `TestSeatRace` from 4 in 48 runs to 0 in 240. This is evidence from one worker on the dev server, not proof. Details: [docs/debugging.md](docs/debugging.md).

## Limitations and production considerations

*Production* options are not implemented.

- **Payments:** idempotency keys are in worker memory, so a retry after a crash or on another worker charges again. Exhausted charge retries fail the order and release its seats even when the outcome is unknown. *Production:* durable keys, reconciliation.
- **Consistency and recovery:** order and flight are not updated atomically; they converge only while Temporal, a worker and both workflows keep running, with no time bound. A terminated or unexpectedly failed order leaves seats held; a terminated flight loses inventory. *Production:* hold leases.
- **Scalability and persistence:** seat commands are serial per flight; finished orders vanish with history retention (24 h on the dev server); the ledger grows per order. *Production:* a booking system of record.
- **Security:** no authentication (the order ID is the access token); the payment code is unencrypted in event history. *Production:* accounts, a Payload Codec.
- **Operations:** reads need a running worker; no metrics; multi-worker behaviour untested.

## Assumptions

- Three automatic payment attempts in total, 10 s each; an attempt lost to a worker crash counts.
- Any well-formed 5-digit code is valid; the configured always-fail code exists for demos.
- The hold timer starts at the first seat selection and restarts, without limit, only when the selection actually changes; re-submitting the same seats is a no-op. It stops once payment is accepted.
- An order with no seats expires after the same duration.
- After a final failure, the user starts a new order.
