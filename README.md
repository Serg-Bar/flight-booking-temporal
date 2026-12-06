# Flight Booking System — Temporal

A flight seat reservation and payment system: a Go REST API and a Go Temporal worker behind a small React and TypeScript app, running against `temporal server start-dev`.

## System overview

- A user creates an order for a flight, selects seats and pays with a 5-digit code.
- **One workflow per order** runs it end to end: a 15-minute seat hold that restarts on seat changes and releases the seats on expiry, payment validation (10 s per attempt, 3 attempts, 15% simulated failure), then charge, booking and confirmation, or failure with a reason.
- **One workflow per flight** owns the seat inventory and applies seat commands one at a time, which prevents double booking.
- The web app shows the order status and the seat timer, with distinct feedback for a seat conflict, an expired hold, a failed payment and an unknown outcome.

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

Solid arrows represent runtime communication. Dotted arrows represent logical orchestration rather than direct function calls.

Temporal Server manages durable workflow histories, task scheduling, timers and retries. The Go worker polls the task queue and executes the registered workflow and activity code.

Each workflow owns its business state. Workflow state is reconstructed through deterministic replay of its event history.

The simulated payment gateway maintains non-durable state in worker memory, unlike the durable workflow state managed by Temporal.

- **Go REST API** (`internal/api`): stateless; validates input and turns requests into Temporal start, Update and Query calls.
- **`OrderWorkflow`** (`internal/order`): owns an order's status, seats, version and hold timer, and runs its payment.
- **`FlightWorkflow` and `Ledger`** (`internal/inventory`): a long-running workflow per flight around a plain Go `Ledger` that holds the seat rules.
- **Activities:** `ApplyInventoryCommand` sends a seat command to the flight; `ValidatePayment` and `ChargePayment` call the gateway; `SendConfirmation` logs.
- **Simulated payment gateway** (`internal/payment`): random latency, a configurable failure rate, charges de-duplicated by idempotency key.
- **React frontend** (`web`): polls the API and shows a local countdown.

The optional [code walkthrough](docs/code-walkthrough.md) explains the code file by file.

## Running the application

Prerequisites: Go 1.26+, the [Temporal CLI](https://docs.temporal.io/cli) (`brew install temporal` on macOS), and Node 20.19+ or 22.12+. Frontend dependencies install on first use.

Run each command in its own terminal, from the repository root:

```bash
make temporal   # Temporal dev server on :7233, UI on http://localhost:8233
make worker     # starts the flight inventory workflows, then processes tasks
make api        # REST API on :8080
make web        # web app on http://localhost:5173 (proxies /api to :8080)
```

Open http://localhost:5173. The Temporal UI at http://localhost:8233 shows every order (`order-<id>`) and flight (`flight-<id>`) workflow.

Environment variables; the defaults follow the assignment.

| Variable | Default | Used by | Purpose |
|---|---|---|---|
| `HOLD_DURATION` | `15m` | api | Seat hold timer. Set `2m` to demo expiry. |
| `PAYMENT_FAILURE_RATE` | `0.15` | worker | Simulated validation failure rate |
| `PAYMENT_ALWAYS_FAIL_CODE` | `00000` | worker | A code that always fails, to demo the failure path |
| `PAYMENT_LATENCY` | `1500ms` | worker | Maximum simulated latency of one validation call |
| `FLIGHT_UPDATE_BUDGET` | `500` | worker | Default threshold: commands a flight workflow run handles before it continues as new. Not a hard limit: a run can handle a few more, and continues as new earlier if Temporal suggests it. Read only when a flight workflow is first started. |
| `TEMPORAL_ADDRESS` | `localhost:7233` | both | Temporal frontend |
| `TEMPORAL_NAMESPACE` | `default` | both | Temporal namespace |
| `API_ADDR` | `:8080` | api | Listen address |

## Application walkthrough

Seats marked with a cross (booked) or a clock (held, shown to customers as "temporarily unavailable") belong to other orders.

| Seats reserved, hold timer running | Booking confirmed |
|---|---|
| ![Seats reserved with the hold countdown and the payment form](docs/screenshots/03-seats-reserved-countdown.png) | ![Booking confirmed with a confirmation code](docs/screenshots/05-booking-confirmed.png) |
| **Payment failed after three attempts** (code `00000`) | **Reservation expired, seats released** (`HOLD_DURATION=30s`) |
| ![Payment failed with the reason and the seats released](docs/screenshots/06-payment-failed.png) | ![Reservation expired with the seats released](docs/screenshots/07-reservation-expired.png) |

A confirmed order in the Temporal UI: one `OrderWorkflow` run with its two Updates (`setSeats`, `submitPayment`), its activities and its timers.

![Temporal UI timeline of a completed OrderWorkflow](docs/screenshots/09-temporal-order-workflow.png)

More: [flight selection](docs/screenshots/01-flight-selection.png) · [seat map](docs/screenshots/02-seat-map.png) · [payment processing](docs/screenshots/04-payment-processing.png) · [seat conflict](docs/screenshots/08-seat-conflict.png)

## API

| Method & path | Purpose | Responses |
|---|---|---|
| `GET /api/flights` | Flight catalogue | 200 |
| `GET /api/flights/{id}/seats?orderId=` | Seat map; `mine` marks the caller's seats, other orders are not revealed | 200, 404, 503 |
| `POST /api/orders` `{flightId}` | Create an order (starts its workflow) | 201, 422 |
| `GET /api/orders/{id}` | Order snapshot with `version`, `expiresAt` and `serverTime` | 200, 404, 503 |
| `PUT /api/orders/{id}/seats` `{seats, version}` | Replace the selection (1–6 seats) | 200, 409, 422, 503, 504 |
| `POST /api/orders/{id}/payment` `{code}` | Submit a 5-digit code; payment continues in the background | 202, 409, 422, 503, 504 |

Order statuses: `PENDING` → `SEATS_HELD` → `PAYMENT_PROCESSING` → `CONFIRMED` / `FAILED`, or `EXPIRED`. A failed or expired order reports no seats.

- **409 `seat_conflict`:** a requested seat belongs to another order. The response lists the taken seats; the order keeps its previous selection.
- **409 `invalid_state`:** the order has moved on, or the request is stale. A seat change based on an older `version` is refused, so a delayed or duplicated request cannot undo a newer selection or restart the timer.
- **503 `unavailable`:** Temporal or the worker did not answer. Reads are Temporal Queries and need a running worker.
- **504 `timeout`:** outcome unknown, not failure. The API waited 15 s and Temporal may still apply the change. The web app polls every second until the status settles; a retry does not start a second payment.

## Key architecture decisions

Code references and the full reasoning are in the [walkthrough](docs/code-walkthrough.md#4-concurrency-and-distributed-system-correctness).

**Temporal as the durable state store.** Temporal is the only durable application state store in the current implementation; the simulated payment gateway keeps separate, non-durable state in worker memory. The assignment names entity workflows as an option for inventory, and one store leaves nothing else to run. *Trade-off:* reads need a running worker and depend on history retention.

**One workflow per order, one per flight.** An order reaches its flight through an activity that sends a Temporal Update. *Trade-off:* no transaction spans the two workflows, so they can disagree for a while. The system is designed to converge: the order retries its idempotent inventory command until the flight answers. That holds only while Temporal and a worker are available and both workflows can keep executing, with no guaranteed upper bound.

**A single writer prevents double booking.** Workflow code runs one coroutine at a time and switches only where one blocks. The flight's Update handler never blocks and a hold is all-or-nothing, so each seat command completes before the next starts, without locks or transactions. *Trade-off:* a flight's commands are serial.

**A workflow mutex in the order.** Order handlers do block, so the hold timer, a seat change and a payment can interleave. One `workflow.Mutex`, one rule: take the mutex, re-check the state, then act. Accepting a payment sets the status under the mutex and stops the hold timer, so queued seat changes and second payments are refused. *Trade-off:* requests queue behind a slow inventory call.

**Inventory sequence numbers and order versions.** Activities are at-least-once, so each inventory command carries a per-order sequence number: a repeat gets the stored result, an older one is `stale` and changes nothing, also across continue-as-new. The order's `version` refuses stale browser requests the same way. *Trade-off:* the ledger keeps a record per order.

**Payment idempotency, and its limit.** Four layers guard against a duplicate charge: one workflow per order, one accepted payment per order, one scheduled charge per workflow, and the order ID as the gateway's idempotency key. Temporal does not make an external side effect exactly-once: the last layer is only as durable as the gateway's key store, and the simulated gateway keeps its keys in one worker's memory. If the worker crashes after the gateway call and before Temporal records the result, or the retry runs in a second worker, the retry charges again. With this gateway the system does not guarantee at most one charge across worker crashes or several workers.

**Failure handling.** All explicitly handled business failure paths release the seats through the inventory activity: expiry, three failed validations, the 45 s validation limit, and a failed charge. The release waits for a worker. A forcibly terminated workflow and an unexpected terminal failure release nothing.

**Continue-as-new.** Temporal limits a run to 2,000 Updates, so the flight workflow continues as new, carrying its ledger, once a run has handled `FLIGHT_UPDATE_BUDGET` commands (default 500) or earlier if Temporal suggests it. The budget is a configurable threshold, not a hard limit: it is checked after a workflow task's handlers have run, so a run can handle a few more. Tested with a budget of 5 under concurrent load. *Trade-off:* the payload size limit bounds the ledger.

**Adaptive polling.** The browser polls every 5 s before payment, every 1 s during payment or while an outcome is unknown, and stops at a terminal status. After a failed or expired order the seat map keeps refreshing until it no longer shows the seats as this order's, because the order reports its status slightly before the flight releases them. Whether another order then takes them does not matter. The countdown runs locally from the server's `expiresAt`; the workflow's timer does the expiring. A Temporal Query cannot be subscribed to, so SSE or WebSockets would still poll Temporal on the server or need an event pipeline. *Trade-off:* a change the client did not cause appears at the next poll. The 5 s is the normal polling interval, not a latency guarantee: a slow or failed request, or a hidden tab, makes it longer.

## Testing and verification

```bash
make test   # Go vet + unit/workflow/API tests with -race, frontend tests and type-check
make e2e    # end-to-end against a real dev server started by the test (~45 s)
```

**Automated, on the final code:** 38 Go tests, 24 frontend tests and 6 end-to-end tests pass, also from a clean copy of the repository.

**Earlier verification, not repeated since:** before the later frontend changes, the end-to-end suite passed 19 of 19 full runs, and the seat-race test 240 of 240 runs under heavy parallel load. Eight deliberate bugs, introduced one at a time in a scratch copy, were each caught by at least one test. The Go code those runs exercised has changed only in comments since. These are results of repeated runs, not a guarantee.

- **Business rules:** in the ledger tests a conflict changes nothing, and duplicate and stale commands are harmless.
- **Concurrency:** the hold timer fires while a seat change is in flight (`TestTimerFiresWhileSeatChangeInFlight`); queued seat changes and second payments are refused while paying (`TestRequestsQueuedBehindSeatChange`); 20 concurrent requests for the same seats leave exactly one holder, with a continue-as-new on the way (e2e `TestSeatRace`).
- **Failure recovery:** three real 10-second timeouts fail the order and release its seats (e2e `TestPaymentAttemptTimeout`); a payment that timed out with no worker running is applied when the worker returns, with one charge (e2e `TestTimedOutPaymentIsSettledByReadingStatus`).

**Manual only,** against the real stack:

- Worker crash during payment (`PAYMENT_LATENCY=8s make worker`, pay, restart the worker). Observed: when the worker was back within the 45 s validation window, the order completed; when it was back later, the order failed, released its seats and made no charge. These are results of manual runs, not a guaranteed recovery: an attempt lost in the crash counts as one of the three, and the remaining attempts can still fail.
- Server restart (`make temporal` again): orders, holds and timers survive.

**Not tested:** several workers, React components, and load beyond 20 simultaneous requests for one flight. The walkthrough lists [every level and gap](docs/code-walkthrough.md#10-testing-strategy-and-gaps).

## Debugging investigation

- **Symptom.** With 20 simultaneous requests for one flight, the flight workflow sometimes made no progress for 7 s to more than 90 s, and those requests timed out with 504. No run produced two holders or a double charge.
- **Mechanism.** A Go SDK worker's two default workflow-task pollers share its normal and sticky task queues and prefer the sticky one while it reports a backlog. During stalls both were on the sticky queue while the flight's task waited on the normal one.
- **Fix.** One worker option in [`internal/app/app.go`](internal/app/app.go) gives each queue its own poller.
- **Result,** under load with the race detector: the minimal reproduction ([`e2e/repro`](e2e/repro/stall_test.go)) stalled in 18 of 1,440 bursts before the fix and 0 of 1,440 after; `TestSeatRace` in 4 of 48 runs before and 0 of 240 after.
- **Remaining uncertainty.** Repeated runs on the dev server with one worker are evidence, not proof. The server-side trigger is unexplained, and no multi-node cluster was tested.

Full investigation: [docs/debugging.md](docs/debugging.md).

## Known limitations and production considerations

The right-hand column lists options, not implemented features. The walkthrough gives [the reasoning](docs/code-walkthrough.md#11-limitations-and-production-evolution).

| Limitation | Production consideration |
|---|---|
| Payment idempotency keys live in one worker's memory, so duplicate-charge protection does not survive a worker crash or span several workers. | A provider that stores idempotency keys durably |
| An unknown charge outcome is not reconciled: if every charge attempt fails, the order fails and releases its seats without knowing whether the provider charged. | Reconcile with the provider first; only then void, refund or release the seats |
| An order and its flight can disagree, with no guaranteed bound on how long. | Acceptable here. PostgreSQL alone would not change it: the database and the workflow history still commit separately. |
| Seat commands are processed serially per flight: ample here, a bottleneck for a very busy flight. | At higher scale, I would evaluate whether measured throughput, query requirements, data retention, or operational constraints justify moving inventory to a transactional database such as PostgreSQL. |
| A terminated or unexpectedly failed order workflow leaves its seats held. A terminated flight workflow loses its inventory. | Hold leases that stay pinned during payment; restricted terminate permissions |
| A finished order is readable only until namespace retention removes it (24 h on the dev server). The ledger carries one record per order into every new run. | A system of record for bookings; pruning with a fence that still refuses late commands |
| No authentication: the order ID is the access token. The payment code is never logged or returned, but is stored unencrypted in the event history. | User accounts and order ownership; a Payload Codec |
| Reads need a running worker (503 otherwise), and every open page polls every 1 to 5 s. | A read model fed by workflow events; SSE, with a broker as transport only |
| One worker on the dev server, with no metrics or tracing. Several workers were not tested. | A real cluster and a multi-worker test; alerting on workflow task schedule-to-start latency |

## Assumptions

- **Payment retries:** 3 automatic attempts in total, each with a 10 s timeout. A timed-out attempt, or one interrupted by a worker crash, counts as one.
- **Valid codes:** any 5-digit code is valid; the 15% failure simulates an unreliable gateway. Malformed codes are rejected before any attempt.
- **Hold timer:** it starts when seats are first selected and restarts on every real change; re-submitting the same seats is not one. The assignment sets no limit on restarts, so repeated changes can keep a hold indefinitely. The timer stops once payment is accepted.
- **Abandoned orders:** an order with no seats closes as `EXPIRED` after the same duration. This idle limit is not shown on the page.
- **After the final failure:** the user starts a new order.
