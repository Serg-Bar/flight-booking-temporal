# Flight Booking System — Temporal

A flight seat reservation and payment system: a Go REST API and a Go Temporal worker behind a small React app.

- **One workflow per order** runs it end to end: a 15-minute seat hold that restarts on changes, payment validation (10 s per attempt, 3 attempts, 15% simulated failure), then charge, booking and confirmation.
- **One workflow per flight** owns the seat inventory and applies seat commands one at a time. That is what prevents double booking.

```mermaid
flowchart TB
    web["React web app<br/>adaptive polling, local countdown"]
    api["Go REST API<br/>stateless, Temporal client"]

    subgraph temporal["Temporal dev server: stores state and dispatches tasks, runs no application code"]
        svc["Temporal service<br/>records events, timers and retries"]
        db[("SQLite file<br/>workflow event histories")]
        tq[["Task queue: flight-booking"]]
    end

    subgraph worker["Go worker process: runs all application code"]
        subgraph wf["Workflows: orchestration and state"]
            order["OrderWorkflow, one per order<br/>owns status, seats, version, hold timer"]
            flight["FlightWorkflow, one per flight<br/>owns the seat inventory (Ledger)"]
        end
        subgraph act["Activities: side effects"]
            inv["ApplyInventoryCommand"]
            pay["ValidatePayment<br/>ChargePayment"]
            conf["SendConfirmation<br/>logs, stands in for email or SMS"]
        end
        gw["Simulated payment gateway<br/>in worker memory,<br/>stands in for an external provider"]
    end

    web -->|"REST /api"| api
    api -->|"start workflow, Update, Query"| svc
    svc --- db
    svc --> tq
    tq -->|"workflow and activity tasks, polled by the worker"| worker
    order -.->|"schedules activities"| act
    inv -.->|"Update via Temporal: seat command"| flight
    pay -->|"validate, charge"| gw

    classDef orchestration fill:#dbeafe,stroke:#1d4ed8,color:#111827
    classDef execution fill:#dcfce7,stroke:#15803d,color:#111827
    classDef storage fill:#f3f4f6,stroke:#4b5563,color:#111827
    classDef external fill:#ffedd5,stroke:#c2410c,color:#111827
    class order,flight orchestration
    class inv,pay,conf execution
    class svc,db,tq storage
    class gw external
```

Solid arrows are direct calls. Dotted arrows are logical: a workflow does not call an activity or another workflow itself. It records a command, the Temporal service puts a task on the queue, and the worker picks it up. Each workflow owns its state, and Temporal persists that state as the workflow's event history.

**More detail:** [docs/code-walkthrough.md](docs/code-walkthrough.md) explains the code file by file, with sequence diagrams, the concurrency reasoning and a design review.

## Walkthrough

Screenshots of the running application (headless Chrome, 1280 px wide). The grey and orange seats belong to other orders.

| Seats reserved, hold timer running | Booking confirmed |
|---|---|
| ![Seats reserved with the hold countdown and the payment form](docs/screenshots/03-seats-reserved-countdown.png) | ![Booking confirmed with a confirmation code](docs/screenshots/05-booking-confirmed.png) |
| **Payment failed after three attempts** (code `00000`) | **Reservation expired, seats released** (`HOLD_DURATION=30s`) |
| ![Payment failed with the reason and the seats released](docs/screenshots/06-payment-failed.png) | ![Reservation expired with the seats released](docs/screenshots/07-reservation-expired.png) |

The confirmed order in the Temporal UI: one `OrderWorkflow` run with its two Updates (`setSeats`, `submitPayment`), its activities and its timers. The **Event History** tab lists the 47 events behind this view.

![Temporal UI timeline of a completed OrderWorkflow](docs/screenshots/09-temporal-order-workflow.png)

More: [flight selection](docs/screenshots/01-flight-selection.png) · [seat map](docs/screenshots/02-seat-map.png) · [payment processing](docs/screenshots/04-payment-processing.png) · [seat conflict](docs/screenshots/08-seat-conflict.png)

## Running it

Prerequisites: Go 1.26+ (required by the Temporal Go SDK; developed on 1.27), the [Temporal CLI](https://docs.temporal.io/cli) (`brew install temporal` on macOS), and Node 20.19+ or 22.12+ (required by Vite 8; developed on Node 24).

Run each command in its own terminal, from the repository root:

```bash
make temporal   # Temporal dev server on :7233, UI on http://localhost:8233
make worker     # starts the flight inventory workflows, then processes tasks
make api        # REST API on :8080
make web        # web app on http://localhost:5173 (proxies /api to :8080)
```

Open http://localhost:5173. The Temporal UI at http://localhost:8233 shows every order (`order-<id>`) and flight (`flight-<id>`) workflow with its full history.

### Configuration

Environment variables. The defaults follow the assignment.

| Variable | Default | Used by | Purpose |
|---|---|---|---|
| `HOLD_DURATION` | `15m` | api | Seat hold timer. Set `2m` to demo expiry. |
| `PAYMENT_FAILURE_RATE` | `0.15` | worker | Simulated validation failure rate |
| `PAYMENT_ALWAYS_FAIL_CODE` | `00000` | worker | A code that always fails, to demo the failure path |
| `PAYMENT_LATENCY` | `1500ms` | worker | Maximum simulated latency of one validation call |
| `FLIGHT_UPDATE_BUDGET` | `500` | worker | Commands a flight workflow run handles before continue-as-new. Read only when a flight workflow is first started. |
| `TEMPORAL_ADDRESS` | `localhost:7233` | both | Temporal frontend |
| `TEMPORAL_NAMESPACE` | `default` | both | Temporal namespace |
| `API_ADDR` | `:8080` | api | Listen address |

### Demo script

Every scenario was run against the real stack on the final code.

| Scenario | How | What you see |
|---|---|---|
| Happy path | Book a flight, pick seats, **Reserve**, enter `12345`, **Pay** | Countdown, "Processing payment…", then "Booking confirmed" with a confirmation code |
| Timer refresh | Change the selection and press **Update seats** | The countdown restarts at 15:00 (the same seats again do not restart it) |
| Expiry | `HOLD_DURATION=2m make api`, reserve seats, wait | "Reservation expired"; the seats become available |
| Payment failure | Pay with `00000` | Three attempts (see the worker log or Temporal UI), then "Payment could not be validated after 3 attempts" and released seats |
| Seat conflict | Open one flight in two browser windows, select the same seat in both, press **Reserve** in each | The second gets "some seats are no longer available" and the seat is outlined |
| Stale seat change | Reserve seats, then send an out-of-date request (the order ID is on the page): `curl -X PUT localhost:8080/api/orders/<id>/seats -d '{"seats":["9A"],"version":0}'` | 409 `invalid_state`. The order keeps its seats and its timer. |
| Timeout recovery | Reserve seats, stop the worker, enter a code, **Pay**, wait 15 s, start the worker | A neutral "no answer yet, it may still go through" notice, not "payment failed". Once the worker is back: "Booking confirmed". |
| Worker crash during payment | `PAYMENT_LATENCY=8s make worker`, pay, stop the worker, start it again within 45 s | The order completes. The interrupted attempt counts as one of the three. With the worker down for more than 45 s, the order fails with "could not be validated in time", releases its seats and makes no charge. |
| Server restart | Stop and restart `make temporal` | Orders, holds and timers survive (state is in `.temporal/booking.db`) |

## API

| Method & path | Purpose | Responses |
|---|---|---|
| `GET /api/flights` | Flight catalogue | 200 |
| `GET /api/flights/{id}/seats?orderId=` | Seat map; `mine` marks the caller's seats, other orders are not revealed | 200, 404, 503 |
| `POST /api/orders` `{flightId}` | Create an order (starts its workflow) | 201, 422 |
| `GET /api/orders/{id}` | Order snapshot with `version`, `expiresAt` and `serverTime` | 200, 404, 503 |
| `PUT /api/orders/{id}/seats` `{seats, version}` | Replace the selection (1–6 seats) | 200, 409 `seat_conflict` (with `seats`) or `invalid_state`, 422, 503, 504 `timeout` |
| `POST /api/orders/{id}/payment` `{code}` | Submit a 5-digit code; payment continues in the background | 202, 409 `invalid_state`, 422, 503, 504 `timeout` |

Order statuses: `PENDING` → `SEATS_HELD` → `PAYMENT_PROCESSING` → `CONFIRMED` / `FAILED`, or `EXPIRED`. A failed or expired order reports no seats.

- **504 means "outcome unknown", not failure.** The API waited 15 s without an answer, and Temporal may still apply the change. The web app shows a neutral notice and polls every second until the status settles. A retry does not start a second payment (§3).
- **503** means Temporal or the worker did not answer. Reads are Temporal Queries and need a running worker.
- **`version`** counts the seat changes applied to an order. A change based on an older version is refused with 409 `invalid_state`, so a delayed or duplicated request cannot undo a newer selection or restart the timer.

## Project layout

```
cmd/api, cmd/worker        entry points
internal/catalog           seed flights and seat layouts
internal/inventory         Ledger (seat rules, plain Go) + FlightWorkflow + inventory activity
internal/order             OrderWorkflow, payment and confirmation activities
internal/payment           simulated gateway: validation with failure rate, idempotent charge
internal/api               HTTP handlers, Temporal-backed service, error mapping
internal/app               worker wiring shared by cmd/worker and the e2e tests
e2e                        end-to-end tests against a real Temporal dev server
e2e/repro                  minimal reproduction of the worker stall (build tag `repro`, not run by make)
web                        React + TypeScript + Vite + TanStack Query
docs/code-walkthrough.md   the code in detail: flows, concurrency, design review
docs/debugging.md          investigation of the worker stall
docs/screenshots           screenshots used in the walkthrough
```

## Tests

```bash
make test   # Go vet + unit/workflow/API tests with -race, frontend tests and type-check
make e2e    # end-to-end against a real dev server started by the test (~45 s)
```

**Results on the final code:** 38 Go tests, 13 frontend tests and 6 end-to-end tests pass, also from a clean copy of the repository. The end-to-end suite passed 19 of 19 full runs, and the seat-race test passed 240 of 240 runs under heavy parallel load. These are counts from repeated runs, not a guarantee.

Seat rules are tested in plain Go, each workflow in Temporal's test environment with time skipped, and the whole stack against a real dev server. The three tests that matter most:

- **Workflow:** the hold timer fires while a seat change is in flight, and no seat change or second payment is accepted while paying, including requests already queued.
- **End to end:** 20 concurrent requests for the same seats leave exactly one order holding them, with a continue-as-new on the way.
- **End to end:** a payment that times out with no worker running is applied when the worker returns, with one charge.

**Mutation check.** Eight deliberate bugs, introduced one at a time in a scratch copy, were each caught by at least one test.

**Not automated.** A worker crash during payment and a server restart are covered by the demo script only. Several workers were not tested. The frontend tests cover its logic, not its components. [Every level and gap](docs/code-walkthrough.md#10-testing-strategy-and-gaps) is in the walkthrough.

---

## Architecture Decisions, Trade-offs, and Production Considerations

Each decision states what is **implemented** and its trade-off; work that is not implemented is marked **Production**. The full reasoning is in [docs/code-walkthrough.md](docs/code-walkthrough.md).

### 1. Temporal as the durable state store; seat inventory as a per-flight workflow

**Implemented.** Temporal is the only durable application state store in the current implementation; there is no application database. The simulated payment gateway keeps separate, non-durable state in worker memory (§3). Each order's state lives in its `OrderWorkflow`; each flight's seats live in a long-running `FlightWorkflow` (an entity workflow) that wraps a plain Go `Ledger`. The assignment lists seat inventory under "business rules implemented by Temporal" and names entity workflows as an option.

**Why seat commands cannot interleave.** Workflow code runs one coroutine at a time and switches only where one blocks. The flight's Update handler never blocks: it applies the command to the in-memory `Ledger` and returns. Each seat command therefore runs to completion before the next one starts, which prevents double booking without locks or transactions.

**Consistency between the two workflows.** An order and its flight have no transaction across them, so they can disagree: a seat is held in the ledger shortly before the order records it. The system is designed to converge: the order retries its idempotent inventory command until the flight answers. That holds only while Temporal and a worker are available and both workflows can keep executing, and there is no guaranteed upper bound on how long it takes.

**Trade-offs.**

- A flight's commands are processed serially: ample here, a bottleneck for a very busy flight.
- Temporal limits a workflow run to 2,000 Updates, so the flight workflow continues-as-new after at least 500 commands, carrying its ledger. Tested with a budget of 5 under concurrent load.
- At higher scale, I would evaluate whether measured throughput, query requirements, data retention, or operational constraints justify moving inventory to a transactional database such as PostgreSQL. [What that change would touch and what it would not fix](docs/code-walkthrough.md#8-could-postgresql-replace-the-inventory) is in the walkthrough.

### 2. Concurrency and idempotency

| Risk | How it is handled | Evidence |
|---|---|---|
| Two orders want the same seat | The flight workflow applies seat commands one at a time; a hold is all-or-nothing | Ledger tests; e2e `TestSeatRace` |
| The hold timer fires while a seat change waits on the inventory | Order handlers do block, so they can interleave. **One `workflow.Mutex` and one rule: take the mutex, re-check the state, then act.** | `TestTimerFiresWhileSeatChangeInFlight` |
| Retried, duplicated or late inventory commands | Each command carries a per-order sequence number. **Equal to the last one → the stored result is returned; lower → `stale`, nothing changes.** The records survive continue-as-new. | Ledger duplicate and stale tests |
| Seat change during payment, or double payment | Payment acceptance switches the status under the mutex; later and queued requests are refused | `TestRequestsQueuedBehindSeatChange` |
| A delayed seat request arrives after a newer one | Refused by the order `version` check | e2e `TestLateSeatChangeIsRefused` |
| A request times out but is applied later | 504 means "outcome unknown"; the client reads the status | e2e `TestTimedOutPaymentIsSettledByReadingStatus` |

### 3. Payment: duplicate-charge protection and recovery

**Implemented sequence**, run by the order workflow once a payment is accepted:

1. The hold timer stops, so seats do not expire mid-payment.
2. `ValidatePayment`: 10 s per attempt, 3 attempts. A 45 s limit covers validation as a whole, including any wait for a worker. It is not a limit on the order.
3. `ChargePayment`, with the order ID as idempotency key.
4. `Book` the seats, retried with no attempt limit. Only the order can release its holds, so a paid order keeps its seats.
5. `CONFIRMED`, then a best-effort confirmation.

**Duplicate-charge protection** has four layers:

- one workflow per order (workflow ID `order-<id>`, reuse policy *reject duplicate*);
- one accepted payment per order (status change under the workflow mutex);
- one scheduled charge per workflow (on replay a completed activity is read from history, not run again);
- de-duplication by key in the gateway, because activities are at-least-once: an attempt whose completion was not recorded runs again.

**Limit of the simulation.** The last layer is only as durable as the gateway's key store, and the simulated gateway keeps its keys in the memory of one worker process. If the worker crashes after the gateway call and before Temporal records the result, or the retry runs in a second worker, the retry charges again. With this gateway the system does not guarantee at most one charge across worker crashes or several workers. **Production:** a provider that stores idempotency keys durably. A charge whose outcome is still unknown must first be reconciled with the provider; only then can the order decide to void, refund or release the seats.

**Recovery.** All explicitly handled business failure paths release the seats through the inventory activity: expiry, three failed validations, the validation limit, and a failed charge. The release needs workflow execution to resume, so it waits for a worker; the Temporal service enforces the 45 s limit even without one. Known exceptions: a forcibly terminated workflow and an unexpected terminal failure release nothing.

### 4. Real-time updates: adaptive polling and a local countdown

**Implemented.** The browser polls the order every 5 s while it is `PENDING` or `SEATS_HELD`, every 1 s during payment or while a request's outcome is unknown, and not at all once the status is terminal. One refetch is scheduled just after `expiresAt`. The countdown runs in the browser from the server's `expiresAt`, corrected for clock skew. The workflow's timer does the expiring; the client only displays it.

**Why not SSE or WebSockets.** The source of truth is a Temporal Query, which cannot be subscribed to, so a push endpoint would still poll Temporal on the server or need an event pipeline (§6). **Trade-off:** up to 5 s of delay for a change the client did not cause.

### 5. Deliberately not built

| Not built | Why |
|---|---|
| A message broker (Kafka, NATS, RabbitMQ) | It would be event transport only; the workflows would stay the source of truth. Nothing in the assignment consumes events, and a broker is more infrastructure to run. |
| Hold leases | They protect against an operator terminating an order workflow, and must not expire during payment (see limitations) |
| An inventory or payment interface | Speculative with one implementation each. The `Ledger` is already isolated and would move intact. |
| Void/refund, authentication, pricing | Out of scope, or not needed by the simulated flows |

### 6. Path to event-driven at production scale

**Not implemented.** A sketch; [more in the walkthrough](docs/code-walkthrough.md#events-and-push-updates).

- The order workflow would publish an event after each status change from a retried activity (at-least-once), with a dedicated per-order event number. The existing `version` counts seat changes only.
- With that number consumers can drop duplicates. They can drop an older event only if every event is a full snapshot of the order; change-style events that arrive out of order must be buffered, or resolved by re-reading the order.
- A broker would carry the events to browsers (SSE) and to durable consumers. It is transport, not a second source of truth.
- For events published from a workflow, Temporal's durable activity scheduling does the job of a Transactional Outbox. Inventory in PostgreSQL would need an outbox row in the seat change's own transaction.

### 7. Sensitive data

**Implemented.** The payment code is validated (`^\d{5}$`) in the API and again in the workflow. It is not logged, not returned by any query and not included in any error message. The seat map does not expose other orders' IDs, which act as access tokens.

**Limitation.** The code is in the workflow's event history, which Temporal stores unencrypted and shows in its UI. **Production:** a Payload Codec with a codec server.

## Stall under a burst of requests

The end-to-end seat race exposed an intermittent stall: with 20 simultaneous requests for one flight, the flight workflow sometimes made no progress for 7 s to more than 90 s, and those requests timed out with 504. No run produced two holders or a double charge.

**Cause.** A Go SDK worker's two default workflow-task pollers share its normal and sticky task queues and prefer the sticky one while it reports a backlog. During stalls both were on the sticky queue while the flight's task waited on the normal one. **Fix.** One worker option in [`internal/app/app.go`](internal/app/app.go) gives each queue its own poller. **Result,** under load with the race detector:

| | Default pollers | With the fix |
|---|---|---|
| Minimal reproduction ([`e2e/repro`](e2e/repro/stall_test.go)): bursts that stalled | 18 of 1,440 | 0 of 1,440 |
| `TestSeatRace`: runs that stalled | 4 of 48 | 0 of 240 |

This is evidence from repeated runs on the dev server, not proof. The server-side trigger is unexplained and no multi-node cluster was tested. Details: [docs/debugging.md](docs/debugging.md).

## Known limitations and production improvements

In addition to those stated above: serial processing per flight (§1), the unencrypted payment code (§7) and polling cost (§4).

| Limitation | Production improvement |
|---|---|
| The simulated gateway keeps idempotency keys in one worker's memory, so duplicate-charge protection does not survive a worker crash or span several workers. An unknown charge outcome is not reconciled. (§3) | A provider's durable idempotency keys; reconciliation with the provider before deciding to void, refund or release seats |
| An order and its flight can disagree, with no guaranteed bound on how long (§1) | Acceptable here. Moving inventory to PostgreSQL alone would not change it: the database and the workflow history still commit separately, so the idempotent command and the retry stay. |
| Terminating an order workflow leaves its seats held; terminating a flight workflow loses its inventory | Hold leases that the order renews or pins once payment is accepted, so a hold cannot lapse during payment or while a charge outcome is unknown. Restricted terminate permissions. |
| The ledger keeps one record per order and passes them all to each new run, so Temporal's payload size limit caps the orders per flight | Prune closed orders' records, but only with a retention period or a fence that still refuses a late command. Dropping a record outright would let a stale `hold` re-hold seats for a finished order. |
| Reads need a running worker (503 otherwise). A finished order is readable only until the namespace's retention period removes it (24 h on the dev server). | A read model fed by events; a system of record for bookings |
| A worker crash during validation uses one of the three attempts. A repeated `POST /orders` creates an extra empty order, which expires. | A workflow-level loop that counts only declines; an `Idempotency-Key` header used as the workflow ID |
| The stall has not recurred since the poller fix, tested on the dev server with one worker. Under a burst the server still aborts and retries some Updates, which slows them. | Verify on a real cluster; alert on workflow task schedule-to-start latency |
| No authentication; the order ID is the access token | User accounts; order ownership checked in the API |
| Dev server, single namespace, no metrics or tracing | A real cluster, worker autoscaling, metrics and tracing |

## Assumptions

- **Payment retries:** the 3 attempts are automatic, 3 in total, each with a 10 s timeout. A timed-out attempt counts as one.
- **Valid codes:** any 5-digit code is valid; the 15% failure simulates an unreliable gateway. Malformed codes are rejected before any attempt.
- **Hold timer:** it starts when seats are first selected and restarts on every real change. The assignment sets no limit on restarts, so a user who keeps changing seats can keep a hold indefinitely. It no longer expires once payment is accepted.
- **Abandoned orders:** an order with no seats closes as `EXPIRED` after the same duration. This idle limit is not shown on the page.
- **After the final failure:** the order fails and the user starts a new one.
