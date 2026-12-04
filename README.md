# Flight Booking System — Temporal

A flight seat reservation and payment system: a Go REST API and a Go Temporal worker behind a small React app.

- **One workflow per order** runs it end to end: a 15-minute seat hold that restarts on changes, payment validation (10 s per attempt, 3 attempts, 15% simulated failure), then charge, booking and confirmation.
- **One workflow per flight** owns the seat inventory and applies seat commands one at a time. That is what prevents double booking.

```
Browser (React)  ── REST + adaptive polling ──►  API server (Go, stateless)
                                                     │ Temporal client
                                                     ▼
                                          Temporal dev server (--db-filename)
                                                     │
                                                     ▼
                                               Worker (Go)
                                                ├─ OrderWorkflow   one per order: timer, payment, booking
                                                ├─ FlightWorkflow  one per flight: seat inventory (Ledger)
                                                └─ Activities      inventory commands, payment, confirmation
```

## Running it

Prerequisites: Go 1.26+ (required by the Temporal Go SDK; developed on 1.27), the [Temporal CLI](https://docs.temporal.io/cli), and Node 20.19+ or 22.12+ (required by Vite 8; developed on Node 24).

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
| `API_ADDR` | `:8080` | api | Listen address |

### Demo script

Every scenario was run against the real stack. Expiry, stale seat change, timeout recovery and server restart were repeated on the final code.

| Scenario | How | What you see |
|---|---|---|
| Happy path | Book a flight, pick seats, **Reserve**, enter `12345`, **Pay** | Countdown, "Processing payment…", then "Booking confirmed" with a confirmation code |
| Timer refresh | Change the selection and press **Update seats** | The countdown restarts at 15:00 (re-submitting the same seats does not restart it) |
| Expiry | `HOLD_DURATION=2m make api`, reserve seats, wait | "Reservation expired"; the seats become available |
| Payment failure | Pay with `00000` | Three attempts (visible in the worker log and Temporal UI), then "Payment could not be validated after 3 attempts" and released seats |
| Seat conflict | Two browser windows, same flight, reserve the same seat | The second gets "some seats are no longer available" and the seat is outlined |
| Stale seat change | Reserve seats, then send an out-of-date request (the order ID is shown on the page): `curl -X PUT localhost:8080/api/orders/<id>/seats -d '{"seats":["9A"],"version":0}'` | 409 `invalid_state`. The order keeps its seats and its timer. |
| Timeout recovery | Reserve seats, stop the worker, enter a code, **Pay**, wait 15 s, start the worker again | A neutral "no answer yet, it may still go through" notice, not "payment failed". Once the worker is back: "Booking confirmed". |
| Worker crash during payment | `PAYMENT_LATENCY=8s make worker`, pay, stop the worker, start it again within 45 s | The order completes. The interrupted attempt counts as one of the three. |
| Long outage | As above, but keep the worker down for more than 45 s (the limit on payment validation) | On restart the order fails with "could not be validated in time" and the seats are released. No charge. |
| Server restart | Stop and restart `make temporal` | Orders, holds and timers survive (the dev server persists to `.temporal/booking.db`) |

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

- **504 means "outcome unknown", not failure.** The API waited 15 s without an answer, and Temporal may still apply the change. The web app shows a neutral notice and polls the order every second until the status settles. A retry does not start a second payment: it is refused while the first is being processed (§3).
- **503** means Temporal or the worker did not answer. Reads are Temporal Queries and need a running worker; without one they return 503 within 5 s, and the web app keeps showing the last known status.
- **`version`** counts the seat changes applied to an order. A seat change based on an older version is refused with 409 `invalid_state`, unless it asks for the seats the order already has. This stops a delayed or duplicated request from undoing a newer selection or restarting the timer.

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
docs/debugging.md          investigation of the worker stall
```

## Tests

```bash
make test   # Go vet + unit/workflow/API tests with -race, frontend tests and type-check
make e2e    # end-to-end against a real dev server started by the test (~45 s)
```

**Results on the final code:** 38 Go tests, 13 frontend tests and 6 end-to-end tests pass. `make build`, `make test` and `make e2e` also pass from a clean copy of the repository. The end-to-end suite passed 16 of 16 full runs (the last 6 on the final code), and the seat-race test passed 240 of 240 runs under heavy parallel load. These are counts from repeated runs, not a guarantee.

| Level | What is covered |
|---|---|
| `Ledger` (plain Go) | Hold, change, release, book; all-or-nothing conflicts. A duplicate command returns its stored result. A stale command changes nothing. A closed order cannot hold again. |
| `OrderWorkflow` (Temporal test environment, time skipped) | Happy path, timer start and restart, expiry, seat conflict, failed validation and failed charge (seats released), success on retry. **The timer firing while a seat change is in flight.** **No seat change or second payment while paying**, including requests already queued. A late seat change is refused. |
| `FlightWorkflow` | Continue-as-new hands over the full ledger. Malformed commands are rejected. |
| Payment gateway | 50 concurrent charges with one key create one charge. Failure rate within ±1% of 15% over 20,000 calls. |
| API handlers and service | Status-code mapping, input validation before Temporal, seat map hides other orders. Error mapping is tested against the SDK's real error values. |
| End to end (real server) | Happy path over HTTP with a rejected double payment. A late seat change is refused. A failed payment releases seats. **20 concurrent requests for the same seats: exactly one order holds them**, with at least one continue-as-new on the way. **A payment that times out with no worker running is applied when the worker returns, with one charge.** Three real 10-second timeouts fail the order in about 33 s. |
| Frontend | Polling interval per status, countdown with clock-skew correction, "outcome unknown" errors, the version sent with a seat change. |

**Mutation check.** Eight deliberate bugs, introduced one at a time in a scratch copy, were each caught by at least one test: the mutex re-checks, the version check, seat release on failure and expiry, the timeout mapping, and the charge failure path.

**Manual only.** A worker crash during a validation attempt and a Temporal server restart are covered by the demo script, not by automated tests.

---

## Architecture Decisions, Trade-offs, and Production Considerations

Each decision states what is **implemented** and its trade-off. Work that is not implemented is marked **Production**. All limitations are collected in one table at the end.

### 1. Temporal is the only store; seat inventory is a per-flight workflow

**Implemented.** There is no separate application database. All state lives in Temporal's own persistence (a SQLite file under the dev server):

- **Orders:** each order's state lives in its `OrderWorkflow`.
- **Seats:** each flight's seats live in a long-running `FlightWorkflow` (an entity workflow) that wraps a plain Go `Ledger`.
- **Catalogue:** static seed data. The API is stateless.

**Why.** The assignment lists seat inventory under "business rules implemented by Temporal" and names entity workflows as an option. Temporal runs a workflow's handlers one at a time, and the flight's Update handler does not block, so each seat command is applied atomically with respect to the others on that flight. This serial execution prevents double booking without locks or transactions; the ledger tests and a 20-request race against a real server confirm it. With a single store there is nothing to reconcile after a crash.

| Alternative | Why not here |
|---|---|
| Postgres with transactions or row locks | A sound choice, and the one I would use at airline scale. Here it adds a second store, a schema and migrations, and the order workflow would need the same idempotency rules anyway. |
| In-memory map in the worker | Lost on restart while the order workflows carry on. Not correct. |
| Signals with reply signals instead of Updates | Needs a hand-written request/response protocol. Updates give synchronous accept/reject (an immediate 409 for a taken seat) and validators. |

**Trade-offs.**

- A flight's commands are processed serially. That is ample here; a very busy flight would be throughput-bound.
- Temporal terminates a workflow run after 2,000 Updates, so the flight workflow continues-as-new once it has handled at least 500 commands, carrying its ledger. Tested with a budget of 5 under concurrent load.

### 2. Concurrency and idempotency

| Risk | How it is handled | Evidence |
|---|---|---|
| Two orders want the same seat | The flight workflow applies seat commands one at a time; a hold is all-or-nothing | Ledger tests; e2e race (20 requests, 1 holder) |
| The hold timer fires while a seat change waits on the inventory | Update handlers run concurrently with the main loop. **One `workflow.Mutex` and one rule: take the mutex, re-check the state, then act.** Seat changes, payment acceptance and expiry all follow it. | `TestTimerFiresWhileSeatChangeInFlight`; fails without the mutex |
| Retried, duplicated or late inventory commands | Each command carries a per-order sequence number. **Equal to the last one → the stored result is returned; lower → `stale`, nothing changes.** The records survive continue-as-new. | Ledger duplicate and stale tests |
| Seat change during payment, or double payment | Payment acceptance switches the status under the mutex; later requests get 409. Requests already waiting for the mutex re-check the state. | `TestNoSeatChangeOrSecondPaymentDuringPayment`; `TestRequestsQueuedBehindSeatChange` |
| A delayed seat request arrives after a newer one | Refused by the order `version` check (see API) | `TestStaleSeatChangeCannotOverwriteNewerSelection`; e2e `TestLateSeatChangeIsRefused` |
| A request times out but is applied later | 504 means "outcome unknown"; the client reads the status | `TestTranslate`; e2e `TestTimedOutPaymentIsSettledByReadingStatus` |
| Repeated HTTP requests | Repeating the current seats is a no-op. A repeated payment is rejected by the status check. A repeated create makes a second empty order, which expires. | Workflow and e2e tests |

### 3. Payment: at most one charge, and recovery

**Implemented sequence**, run by the order workflow once a payment is accepted:

1. The hold timer stops, so seats do not expire mid-payment.
2. `ValidatePayment`: 10 s per attempt, 3 attempts with backoff. **A 45 s limit covers validation as a whole** (all attempts and their backoff). It is not a limit on the booking: the steps below run after it.
3. `ChargePayment`, with the order ID as idempotency key.
4. `Book` the seats, retried until it succeeds.
5. `CONFIRMED`, then a best-effort confirmation.

**One charge per order.** An idempotency key does nothing unless something enforces it. Four layers each close a different window:

| Layer | Closes | Enforced by |
|---|---|---|
| One workflow per order | Two processes charging one order | Workflow ID `order-<id>`, reuse policy *reject duplicate* |
| One accepted payment per order | Double-click, repeated `POST /payment` | Status change under the workflow mutex |
| Charge runs once per workflow | Worker restart or replay | Temporal records the completed activity; replay does not re-run it |
| Gateway deduplicates by key | An attempt that charged but whose completion was lost, then retried (possibly concurrently) | Atomic check-and-insert keyed by order ID in the simulated gateway |

The simulated gateway keeps its keys in worker memory. That covers retries and concurrent attempts within one process, but not a worker crash between the gateway call and Temporal recording the result. **Production:** a real provider stores idempotency keys durably, which closes that window.

**Recovery.**

- **A paid order keeps its seats.** They stay held by the order, and only the order can release them, so `Book` can fail only for infrastructure reasons. It is idempotent and retried until it succeeds.
- **Validation ends within 45 s.** With the worker down for longer, the order fails with "could not be validated in time" and releases its seats. Verified manually.
- **Every failure path releases the seats:** expiry, three failed validations, the validation limit, and a failed charge (tested with a mocked activity, because the simulated gateway cannot fail a charge).
- **Restarts.** The worker, the API and the dev server (started with `--db-filename`, so its state persists) can restart at any time.
- **Production:** a void or refund step for a charge whose outcome is unknown.

### 4. Real-time updates: adaptive polling and a local countdown

**Implemented.** The browser polls `GET /api/orders/{id}` at a rate set by the order status:

| Status | Polling | Reason |
|---|---|---|
| `PENDING`, `SEATS_HELD` | Every 5 s, plus one refetch 750 ms after `expiresAt` | Only the user's own actions or expiry change the order, and the expiry time is known |
| `PAYMENT_PROCESSING`, or a request with no answer yet | Every 1 s | The result arrives within seconds and the user is waiting |
| `CONFIRMED`, `FAILED`, `EXPIRED` | Stopped | Terminal statuses do not change |

Polling pauses in a hidden tab and refetches on focus. Measured in the running app: 3 order requests in 15 s while seats were held, 0 after confirmation, and the expired status shown 0.7 s after the server-side expiry.

**The countdown runs in the browser.** The server returns an absolute `expiresAt` and its own `serverTime`; the browser ticks once a second and corrects for clock skew. The workflow's timer does the expiring; the client only displays it.

**Why not SSE or WebSockets.** The source of truth is a Temporal Query, which cannot be subscribed to, so a push endpoint would still poll Temporal on the server or need an event pipeline (§6). Polling is stateless and survives API restarts.

**Trade-off:** up to 5 s of delay for a change the client did not cause, and more requests per user than push would need.

### 5. Deliberately not built

In addition to push updates (§4) and payload encryption (§7):

| Not built | Why |
|---|---|
| A separate database or cache | Temporal already provides durable state, timers and retries (§1) |
| A message broker (Redis Pub/Sub, Kafka, RabbitMQ) | Nothing in the assignment consumes events, and polling covers the web app. A broker would add infrastructure and a second source of truth. §6 shows where it would fit. |
| "Attempt 2 of 3" in the UI | Workflow code cannot see a running activity's attempt number. A hand-written retry loop would add code for a cosmetic detail. |
| Hold leases | They only protect against an operator terminating an order workflow |
| Void/refund, authentication, pricing, `Idempotency-Key` headers | Out of scope, or not needed by the simulated flows |
| An inventory interface for a future database | Speculative. The `Ledger` is already isolated and would move intact. |

### 6. Path to event-driven at production scale

**Not implemented.** A sketch of how the design would grow.

1. **Emit events from the workflow.** After each status change the order workflow runs a `PublishOrderEvent` activity, retried until it succeeds (at-least-once). Events carry `(orderId, version)` so consumers can drop duplicates and stale events.
2. **Push to browsers** over SSE, fanned out across API replicas with Redis Pub/Sub. Slow polling stays as a fallback.
3. **Durable consumers** (notifications, analytics, fraud) read from Kafka, NATS JetStream or RabbitMQ.

**Transactional Outbox.** For events published from a workflow, Temporal's durable activity scheduling does the outbox's job: the decision to publish is recorded in the workflow history together with the state change, and the activity is retried until it succeeds. This is not a general replacement for the pattern. It covers only state that lives in a workflow, delivery is at-least-once with no ordering across workflows, and consumers must still be idempotent. If seat inventory moved to Postgres, a seat change and its event would need an outbox row written in the same transaction.

### 7. Sensitive data

**Implemented.** The payment code is validated (`^\d{5}$`) in the API and again in the workflow. It is not logged, not returned by any query and not included in any error message. The seat map does not expose other orders' IDs, which act as access tokens.

**Limitation.** The code is part of the workflow's event history (Update argument and activity input), which Temporal stores unencrypted and shows in its UI. **Production:** a Temporal Payload Codec encrypts payloads on the client side, with a codec server for authorised UI access. Failure messages are not encoded by a codec, which is why no message contains the code.

## Stall under a burst of requests

The end-to-end seat race exposed an intermittent stall: with 20 simultaneous requests for one flight, the flight workflow sometimes made no progress for 7 s to more than 90 s, and those requests timed out with 504. No run produced two holders or a double charge.

- **Cause.** By default a Go SDK worker's two workflow-task pollers share its normal and sticky task queues and prefer the sticky one while it reports a backlog. During stalls both pollers were on the sticky queue while the flight's task waited on the normal queue.
- **Fix.** One worker option in [`internal/app/app.go`](internal/app/app.go) gives each queue its own poller. No workflow, activity, API or timeout changed.
- **Result,** under load with the race detector:

| | Default pollers | With the fix |
|---|---|---|
| Minimal reproduction ([`e2e/repro`](e2e/repro/stall_test.go)): bursts that stalled | 18 of 1,440 | 0 of 1,440 |
| `TestSeatRace`: runs that stalled | 4 of 48 | 0 of 240 |

This is evidence from repeated runs on the dev server, not proof. The server-side trigger is unexplained and no multi-node cluster was tested. Details: [docs/debugging.md](docs/debugging.md).

## Known limitations and production improvements

| Limitation | Production improvement |
|---|---|
| The payment code is stored unencrypted in workflow history | Payload Codec + codec server |
| The simulated gateway's idempotency store is in worker memory | A real provider's durable idempotency keys |
| No void or refund step. The simulated charge cannot fail or have an unknown outcome. | A compensation step for an ambiguous charge |
| An operator terminating an order workflow leaves its seats held; terminating a flight workflow loses its inventory | Hold leases in the ledger, or inventory in a database; restricted terminate permissions |
| Reads need a running worker (503 otherwise) | A read model fed by events, or several workers |
| A worker crash during a validation attempt uses one of the three attempts | Count only gateway declines in a workflow-level loop |
| A repeated `POST /orders` creates an extra empty order (it expires) | An `Idempotency-Key` header used as the workflow ID |
| One workflow per flight processes commands serially | Shard inventory by cabin or seat block, or move it to a database |
| The ledger keeps one small record per order and passes the whole ledger to each new run, so Temporal's 2 MB payload limit caps the orders per flight | Drop records of closed orders on continue-as-new |
| A seat change with a stale `version` is refused, not merged; the user re-selects | Sufficient for this flow |
| A request that times out (504) has an unknown outcome until the next status read | Inherent in a synchronous API over an asynchronous system |
| Under a burst of requests for one flight the server still aborts and retries some Updates, which slows them. The stall has not recurred since the poller fix, tested on the dev server only. | Verify on a real cluster; alert on workflow task schedule-to-start latency |
| Polling cost grows with the number of users | SSE + Pub/Sub (§6) |
| No authentication; the order ID is the access token | User accounts, and order ownership checked in the API |
| Single namespace, dev server | Temporal Cloud or a self-hosted cluster, worker autoscaling, metrics and tracing |

## Assumptions

- **Payment retries:** the 3 attempts are automatic, 3 in total, each with a 10 s timeout. A timed-out attempt counts as one.
- **Valid codes:** any 5-digit code is valid; the 15% failure simulates an unreliable gateway. Malformed codes are rejected before any attempt.
- **Hold timer:** it starts when seats are first selected, as in step 2 of the assignment, and restarts on every real change. The assignment sets no limit on restarts, so a user who keeps changing seats can keep a hold indefinitely.
- **Abandoned orders:** an order with no seats closes as `EXPIRED` after the same duration. The page shows a countdown only while seats are held, so this idle limit is not displayed.
- **During payment:** the hold no longer expires once payment is accepted.
- **After the final failure:** the order fails and the user starts a new one.
