# Flight Booking System — Temporal

A flight seat reservation and payment system. A Go REST API and a Go Temporal worker sit behind a small React app. One Temporal workflow runs each order end to end: seat hold with a 15-minute timer that restarts on changes, then payment validation (10 s timeout, 3 attempts, 15% simulated failure), then charge, booking and confirmation. Seat inventory is a per-flight Temporal workflow, so two orders can never hold the same seat.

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

Prerequisites: Go 1.26+ (required by the Temporal Go SDK; developed on 1.27), the [Temporal CLI](https://docs.temporal.io/cli), and Node 20+.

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
| `FLIGHT_UPDATE_BUDGET` | `500` | worker | Commands a flight workflow run handles before continue-as-new |
| `TEMPORAL_ADDRESS` | `localhost:7233` | both | Temporal frontend |
| `API_ADDR` | `:8080` | api | Listen address |

### Demo script

Each scenario below was run against the real stack during development.

| Scenario | How | What you see |
|---|---|---|
| Happy path | Book a flight, pick seats, **Reserve**, enter `12345`, **Pay** | Countdown, "Processing payment…", then "Booking confirmed" with a confirmation code |
| Timer refresh | Change the selection and press **Update seats** | The countdown restarts at 15:00 (re-submitting the same seats does not restart it) |
| Expiry | `HOLD_DURATION=2m make api`, reserve seats, wait | "Reservation expired"; the seats become available |
| Payment failure | Pay with `00000` | Three attempts (visible in the worker log and Temporal UI), then "Payment could not be validated after 3 attempts" and released seats |
| Seat conflict | Two browser windows, same flight, reserve the same seat | The second gets "some seats are no longer available" and the seat is outlined |
| Worker crash during payment | `PAYMENT_LATENCY=8s make worker`, pay, stop the worker, start it again within 45 s | The order completes. The interrupted attempt times out and counts as one of the three. |
| Long outage | As above, but keep the worker down for more than 45 s | On restart the order fails with "could not be validated in time" and the seats are released. No charge. |
| Server restart | Stop and restart `make temporal` | Orders, holds and timers survive, because the dev server persists to `.temporal/booking.db` |

## API

| Method & path | Purpose | Responses |
|---|---|---|
| `GET /api/flights` | Flight catalogue | 200 |
| `GET /api/flights/{id}/seats?orderId=` | Seat map; `mine` marks the caller's seats, other orders are never revealed | 200, 404, 503 |
| `POST /api/orders` `{flightId}` | Create an order (starts its workflow) | 201, 422 |
| `GET /api/orders/{id}` | Order snapshot with `expiresAt` and `serverTime` | 200, 404, 503 |
| `PUT /api/orders/{id}/seats` `{seats}` | Replace the selection (1–6 seats) | 200, 409 `seat_conflict` (with `seats`) or `invalid_state`, 422, 504 |
| `POST /api/orders/{id}/payment` `{code}` | Submit a 5-digit code; payment continues in the background | 202, 409 `invalid_state`, 422 |

Order statuses: `PENDING` → `SEATS_HELD` → `PAYMENT_PROCESSING` → `CONFIRMED` / `FAILED`, or `EXPIRED`.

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
web                        React + TypeScript + Vite + TanStack Query
```

## Tests

```bash
make test   # Go vet + unit/workflow/API tests with -race, frontend tests and type-check
make e2e    # end-to-end against a real dev server started by the test (~45 s)
```

Results on the final code: **33 Go tests** (35 with subtests), **8 frontend tests** and **4 end-to-end tests**, all passing, with `-race`.

| Level | What is covered |
|---|---|
| `Ledger` (plain Go) | Hold, change, release, book. All-or-nothing conflicts. **A duplicate command returns its stored result**, even after the seat was freed. **A stale command cannot overwrite newer state.** A released or booked order cannot hold again. |
| `OrderWorkflow` (Temporal test environment, time skipped) | Happy path. The timer starts at the first selection. An order without seats expires. A real change restarts the timer; the same seats do not. A conflict keeps the previous selection and timer. Three failed validations → `FAILED`, seats released, no charge. Success on retry. **The timer fires while a seat change is in flight** (both outcomes). **No seat change and no second payment while paying.** Input rejection. |
| `FlightWorkflow` | Continue-as-new hands over the full ledger, including duplicate records. Malformed commands are rejected. |
| Payment gateway | **50 concurrent charges with one key create exactly one charge.** The failure rate is within ±1% of 15% over 20,000 calls. |
| API handlers | Status-code mapping (404/409/422/503/504), input validation before Temporal, seat map hides other orders. |
| End to end (real server) | Happy path over HTTP, including a rejected double payment. Failed payment releases seats. **20 concurrent requests for the same seats: exactly one wins**, while the flight workflow continues-as-new several times (budget set to 5). **Real 10-second timeouts:** three hung attempts fail the order in about 33 s. |
| Frontend | Polling interval for each status (stopped at terminal statuses), countdown with clock-skew correction. |

I checked that the interleaving test is meaningful by removing the mutex from the expiry path. Both cases then failed, because expiry released the seats while a hold was in flight.

Worker crash and Temporal server restart are covered by the demo script rather than automated tests. Both were run manually against the final code.

---

## Architecture Decisions, Trade-offs, and Production Considerations

Each decision below gives what was **implemented**, the alternatives, and the trade-off. Future work is marked **Production**.

### 1. Temporal is the only store; seat inventory is a per-flight workflow

**Implemented.** There is no database:
- **Orders:** each order's state lives in its `OrderWorkflow`.
- **Seats:** each flight's seats live in a long-running `FlightWorkflow` (an "entity workflow").
- **Catalogue:** flights are static seed data.
- **API:** stateless. It talks to Temporal only.

**Why.** The assignment puts seat inventory under "business rules implemented by Temporal" and lists entity workflows as an option. Temporal runs a workflow's handlers one at a time, and the flight workflow's update handler never blocks: it only changes an in-memory `Ledger`. So every seat command is atomic with respect to every other command on that flight. Double booking is impossible by construction, with no locks, transactions or extra infrastructure. With one durable store, nothing can disagree after a crash.

| Alternative | Why not here |
|---|---|
| Postgres with transactions or row locks | A sound choice, and the one I would use at airline scale. It adds a second store, a schema, migrations and setup. The order workflow would need the same idempotency rules anyway, so it adds more to run and explain for no gain at this scale. |
| In-memory map in the worker | Lost on restart while the order workflows carry on. Not correct. |
| Signals with reply signals instead of Updates | Needs a hand-written request/response protocol. Updates give synchronous accept/reject (an immediate 409 for a taken seat) and validators. |

**Trade-offs, stated honestly:**
- One flight workflow handles commands one at a time. That is ample here; a very busy flight would be throughput-bound.
- Temporal terminates a workflow run after 2,000 Updates, so the flight workflow **continues-as-new every 500 commands**, carrying its ledger. This is tested with a budget of 5 under concurrent load.
- Status and seat-map reads are Temporal Queries, which need a running worker. Without one the API returns **503** within 5 s, and the UI keeps showing the last known status with a "reconnecting" notice.
- The rules live in `Ledger`, a plain Go type, so they are unit-tested without Temporal.

### 2. Concurrency, race conditions and idempotency

| Risk | How it is handled | Proof |
|---|---|---|
| Two orders want the same seat | Seat commands are applied one at a time by the flight workflow; a hold is all-or-nothing | Ledger tests; e2e race (20 requests, 1 winner) |
| The hold timer fires while a seat change waits on the inventory | Temporal runs update handlers concurrently with the main loop, switching at every await. **One `workflow.Mutex` and one rule:** take the mutex, re-check the state, then act. Seat changes, payment acceptance and expiry all follow it. Validators only reject early. | `TestTimerFiresWhileSeatChangeInFlight`; it fails if the mutex is removed |
| Retried, duplicated or late inventory commands | Every command carries a per-order sequence number. The ledger keeps the last number and its result per order: **equal number → the stored result is returned unchanged; lower → `stale`, nothing changes.** A finished order can never hold again. The Update ID (`order-seq`) also lets Temporal deduplicate within a run; the ledger's records also cover continue-as-new. | Ledger duplicate and stale tests |
| Seat change during payment, or double payment | Payment acceptance switches the status under the mutex; anything after it gets 409 `invalid_state` | Workflow test; e2e double payment |
| Repeated HTTP requests | A repeated seat request replaces the selection with the same seats (a no-op that does not restart the timer). A repeated payment is rejected by the status check. A repeated create makes a second empty order, which expires on its own (see limitations). | Workflow and e2e tests |

### 3. Duplicate payments

An idempotency key prevents nothing unless something enforces it. The guarantee comes from four layers, each closing a different window:

| Layer | Closes | Enforced by |
|---|---|---|
| One workflow per order | Two processes charging one order | Workflow ID `order-<id>`, reuse policy *reject duplicate* |
| One accepted payment per order | Double-click, repeated `POST /payment` | Status change under the workflow mutex |
| Charge runs once per workflow | Worker restart or replay | Temporal records the completed activity; replay never re-runs it |
| Gateway deduplicates by key | An attempt that charged but whose completion was lost, retried (possibly concurrently) | Atomic check-and-insert keyed by order ID in the simulated gateway |

**Limitation:** the simulated gateway's key store is in worker memory. It covers retries and concurrent attempts within one process, but not a worker crash in the window between the gateway call and Temporal recording the completion. **Production:** a real provider stores idempotency keys durably, which closes that window.

### 4. Payment, booking and failure recovery

**Implemented sequence:**

1. Payment accepted. The hold timer stops, so seats cannot expire mid-payment.
2. `ValidatePayment`: 10 s per attempt, 3 attempts with backoff, **45 s overall limit**.
3. `ChargePayment` with the order ID as key.
4. `Book` the seats, retried until it succeeds.
5. `CONFIRMED`, then a best-effort confirmation.

- **Payment success followed by booking failure cannot leave a paid order without seats.** The seats stay held by this order, and only this order can release them, so `Book` can only fail for infrastructure reasons. It is idempotent and retried indefinitely.
- **The overall limit makes "processing" end.** With a worker down for longer than 45 s, the order fails with "could not be validated in time" and releases its seats. This is verified manually, including a Temporal server restart during the outage.
- **Failure paths always release seats:** expiry, three failed validations, overall timeout, and a failed charge.
- **Restarts.** The worker and API can restart at any time. The dev server is started with `--db-filename`; without it, `start-dev` loses everything when it stops.
- **Production:** a void or refund step for a charge whose outcome is unknown. The simulated charge cannot fail.

### 5. Real-time updates: adaptive polling

**Implemented.** The browser polls `GET /api/orders/{id}` at a rate set by the order status:

| Status | Polling | Reason |
|---|---|---|
| `PENDING`, `SEATS_HELD` | Every 5 s, plus one refetch scheduled 750 ms after `expiresAt` | Only the user's own actions (whose responses update the page at once) or expiry change the order, and expiry time is known in advance |
| `PAYMENT_PROCESSING` | Every 1 s | The result arrives within seconds and the user is waiting |
| `CONFIRMED`, `FAILED`, `EXPIRED` | **Stopped** | Terminal states never change |

The seat map refreshes every 5 s while seats can still be chosen and stops once payment starts. Polling pauses in a hidden tab and refetches on focus (TanStack Query defaults).

Measured in the running app:
- 3 order requests in 15 s while seats were held.
- 0 requests in 6 s after confirmation.
- The expired status appeared 0.7 s after the server-side expiry.

**Why not SSE or WebSockets.** The source of truth is a Temporal Query, and queries cannot be subscribed to. An SSE endpoint would still have to poll Temporal on the server, or need an event pipeline (below). Updates are rare and mostly caused by the user's own requests, which return the new state directly. Polling is stateless and survives API restarts. It needs no connection management, sticky sessions or proxy configuration, and it is trivially testable. WebSockets add two-way messaging that nothing here needs.

**Trade-off:** up to 5 s of delay for a change this client did not cause (practically only expiry, which has its own scheduled refetch), and more requests per user than push would need. Fine at this scale.

### 6. The countdown runs in the browser

**Implemented.** The server returns an absolute `expiresAt` and its own `serverTime`. The browser ticks once a second, corrects for client clock skew (`serverTime` against the time the response arrived), and needs no requests to count down.

A server-driven countdown would cost one request or message per user per second and carry no new information. Expiry is deterministic. **The server stays authoritative:** the workflow's timer does the expiring, and the client only displays it, then refetches to show the real outcome.

### 7. Why no Redis Pub/Sub, Kafka or RabbitMQ

Nothing here needs fan-out or asynchronous consumers:
- Each order has a single viewer.
- Durable state and timers are already Temporal's job.
- There are no downstream systems to feed.

A broker would add infrastructure, failure modes and a second source of truth (events against workflow state), with no requirement to justify it. This is YAGNI, deliberately.

### 8. How this could become event-driven at production scale

This is **not implemented**; it is a sketch of the evolution path.

1. **Emit events from the workflow.** After each status change the order workflow runs a `PublishOrderEvent` activity. Temporal retries activities until they succeed, so delivery is **at-least-once**. Events carry `(orderId, version)` so consumers can drop duplicates and stale events.
2. **Push to browsers.** The API holds SSE connections and subscribes to the order's channel. **Redis Pub/Sub** is enough for this ephemeral fan-out across API replicas. Clients keep polling as a fallback, at a lower rate, and refetch on reconnect, because Pub/Sub drops messages when nobody is listening.
3. **Durable consumers** (notifications, analytics, fraud, reporting) read from **Kafka**, **NATS JetStream** or **RabbitMQ** with replay.

**Transactional Outbox.** The classic dual-write problem is committing state to a database and publishing an event as two separate steps, where one can succeed without the other.
- **The pattern:** write the state change and an `outbox` row in **one transaction**. A relay publishes the outbox rows and marks them sent: at-least-once delivery, idempotent consumers.
- **In this design** a separate outbox is not needed: the workflow's event history already plays that role. Once the workflow schedules the publish activity, the scheduling is durably recorded and retried.
- **When it would be needed:** if seat inventory moved to Postgres, a seat change and its event should be written with an outbox in the same transaction.

### 9. Sensitive data

**Implemented:**
- The payment code is validated (`^\d{5}$`) in the API and again in the workflow.
- It is never logged, never returned by a query, and never put in an error message.
- The seat map never exposes other orders' IDs, which act as access tokens.

**Limitation:** the code is part of the workflow's event history (Update argument and activity input), which Temporal stores unencrypted. It is visible in the Temporal UI. It is a simulated code here. **Production:** a Temporal **Payload Codec** encrypts all payloads on the client side; a codec server lets the UI decrypt for authorised users. Note that failure messages are not encoded by a codec, which is why no message contains the code.

### 10. Deliberately not built (KISS / YAGNI)

| Not built | Why |
|---|---|
| Database, broker, cache | Temporal already provides durable state, timers and retries |
| SSE or WebSockets | Adaptive polling meets the requirement with no connection state (§5) |
| Encryption of the payment code | Simulated data. The fix is a standard Payload Codec (§9). |
| "Attempt 2 of 3" in the UI | Workflow code cannot see a running activity's attempt number. A hand-written retry loop would add code for a cosmetic detail; the retry policy does exactly what the assignment describes. |
| Hold leases | They only protect against an operator terminating an order workflow |
| Void/refund, auth, pricing, idempotency headers | Out of scope or not needed by the simulated flows (§3, §4) |
| An inventory interface for a future database | Speculative. The `Ledger` is already isolated and would move intact. |

### 11. Known limitations and production improvements

| Limitation | Production improvement |
|---|---|
| The payment code is stored unencrypted in workflow history | Payload Codec + codec server |
| The simulated gateway's idempotency store is in worker memory | A real provider's durable idempotency keys |
| An operator terminating an order workflow leaves its seats held; terminating a flight workflow loses its inventory (a terminated run cannot continue-as-new) | Hold leases with lazy expiry in the ledger, or inventory in a database; restrict terminate permissions |
| Reads need a running worker (503 otherwise) | A read model (database projection fed by events), or several workers |
| A worker crash during a validation attempt uses one of the three attempts | Acceptable; or count only gateway declines in a workflow-level loop |
| A repeated `POST /orders` creates an extra empty order (it expires) | An `Idempotency-Key` header used as the workflow ID |
| One workflow per flight processes commands serially | Shard inventory by cabin or seat block, or move it to a database |
| The ledger keeps one small record per order for the flight's lifetime | Drop records of closed orders on continue-as-new after a safe delay |
| Polling cost grows with users | SSE + Pub/Sub as in §8 |
| No authentication; the order ID is the access token | User accounts, and order ownership checked in the API |
| Single namespace, dev server | Temporal Cloud or a self-hosted cluster, worker autoscaling, metrics and tracing (SDK interceptors) |

**Observed during testing:** under the concurrent e2e seat race, the worker occasionally logs a single "Failed to process workflow task … premature end of stream" warning for a flight workflow. It happens on the first Update-driven task of a freshly continued run. Temporal retried the task automatically, every invariant held, and the tests passed. It appears to be a transient condition between the dev server and the SDK rather than an application bug, but I have not confirmed the root cause.

### Assumptions

- **Payment retries:** the 3 payment attempts are automatic, 3 in total, each with a 10 s timeout. A timed-out attempt counts as one of them.
- **Valid codes:** any 5-digit code is valid; the 15% failure simulates an unreliable gateway. Malformed codes are rejected before any attempt.
- **Hold timer:** it starts when seats are first selected, as in step 2 of the assignment. It restarts on every real change, but not when the same seats are re-submitted.
- **Abandoned orders:** an order with no seats closes as `EXPIRED` after the same duration.
- **During payment:** the hold no longer expires once payment is accepted.
- **After the final failure:** the order fails and the user starts a new one.
