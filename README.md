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
| `FLIGHT_UPDATE_BUDGET` | `500` | worker | Commands a flight workflow run handles before continue-as-new. Read only when a flight workflow is first started; a flight that already exists keeps the value it was started with. |
| `TEMPORAL_ADDRESS` | `localhost:7233` | both | Temporal frontend |
| `API_ADDR` | `:8080` | api | Listen address |

### Demo script

Each scenario below was run against the real stack during development. Expiry, stale seat change and timeout recovery were run again in the browser on the final code.

| Scenario | How | What you see |
|---|---|---|
| Happy path | Book a flight, pick seats, **Reserve**, enter `12345`, **Pay** | Countdown, "Processing payment…", then "Booking confirmed" with a confirmation code |
| Timer refresh | Change the selection and press **Update seats** | The countdown restarts at 15:00 (re-submitting the same seats does not restart it) |
| Expiry | `HOLD_DURATION=2m make api`, reserve seats, wait | "Reservation expired"; the seats become available |
| Payment failure | Pay with `00000` | Three attempts (visible in the worker log and Temporal UI), then "Payment could not be validated after 3 attempts" and released seats |
| Seat conflict | Two browser windows, same flight, reserve the same seat | The second gets "some seats are no longer available" and the seat is outlined |
| Stale seat change | Reserve seats, then send an out-of-date request by hand (the order ID is shown on the page): `curl -X PUT localhost:8080/api/orders/<id>/seats -d '{"seats":["9A"],"version":0}'` | 409 `invalid_state`: "the seat selection has changed since this request was made". The order keeps its seats and its timer. |
| Timeout recovery | Reserve seats, stop the worker, enter a code, **Pay**, wait 15 s, start the worker again | After 15 s a neutral notice: "We have not had an answer about your payment yet. It may still go through." Never "payment failed". Once the worker is back the page shows "Booking confirmed". |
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
| `PUT /api/orders/{id}/seats` `{seats, version}` | Replace the selection (1–6 seats). `version` is the order's `version` as the client last saw it. | 200, 409 `seat_conflict` (with `seats`) or `invalid_state`, 422, 503, 504 `timeout` |
| `POST /api/orders/{id}/payment` `{code}` | Submit a 5-digit code; payment continues in the background | 202, 409 `invalid_state`, 422, 503, 504 `timeout` |

Order statuses: `PENDING` → `SEATS_HELD` → `PAYMENT_PROCESSING` → `CONFIRMED` / `FAILED`, or `EXPIRED`. A failed or expired order reports no seats, because it no longer holds any.

**504 does not mean the change failed.** It means the API waited 15 s without an answer (for example, no worker was running). Temporal may still apply the change later. The client must read the order status to learn the outcome, and the web app does: it shows a neutral "no answer yet" notice, never "payment failed", and polls the order every second until the status shows what happened. Trying again is safe: a second payment is refused while the first is being processed, and the order is charged once (§3).

**`version`** counts the seat changes applied to an order and is returned with every order snapshot. A seat change based on an older version is refused with 409 `invalid_state` unless it asks for the seats the order already has. This stops a delayed or duplicated request from undoing a newer selection and restarting the timer.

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
```

## Tests

```bash
make test   # Go vet + unit/workflow/API tests with -race, frontend tests and type-check
make e2e    # end-to-end against a real dev server started by the test (~45 s)
```

Results on the final code: **38 Go tests**, **13 frontend tests** and **6 end-to-end tests**. `make build`, `make test` and `make e2e` pass from a clean copy of the repository. The end-to-end suite passed 6 of 6 full runs on the final code (one of them from the clean copy) and 10 of 10 on the version just before it, and the seat-race test passed 240 of 240 runs under heavy parallel load. Before the worker's poller setting was changed it stalled in about 1 run in 10; see "Stall under a burst of requests" below. These are counts from repeated runs, not a guarantee.

| Level | What is covered |
|---|---|
| `Ledger` (plain Go) | Hold, change, release, book. All-or-nothing conflicts. **A duplicate command returns its stored result**, even after the seat was freed. **A stale command cannot overwrite newer state.** A released or booked order cannot hold again. |
| `OrderWorkflow` (Temporal test environment, time skipped) | Happy path. The timer starts at the first selection. An order without seats expires. A real change restarts the timer; the same seats do not. A conflict keeps the previous selection and timer. Three failed validations → `FAILED`, seats released, no charge. A failed charge → `FAILED`, seats released, nothing booked. Failed and expired orders report no seats. Success on retry. **The timer fires while a seat change is in flight** (both outcomes). **No seat change and no second payment while paying**, including requests that were already queued behind a seat change. **A late seat change cannot overwrite a newer one.** Input rejection. |
| `FlightWorkflow` | Continue-as-new hands over the full ledger, including duplicate records. Malformed commands are rejected. |
| Payment gateway | **50 concurrent charges with one key create exactly one charge.** The failure rate is within ±1% of 15% over 20,000 calls. |
| API handlers and service | Status-code mapping (404/409/422/503/504), input validation before Temporal, seat map hides other orders. The mapping from Temporal's errors is tested against the SDK's real error values, including the one it returns for a timed-out Update and the server's "no poller" answer to a read. |
| End to end (real server) | Happy path over HTTP, including a rejected double payment. A late seat change is refused. Failed payment releases seats. **20 concurrent requests for the same seats: exactly one order ends up holding them**, and the flight workflow continues-as-new at least once on the way (budget set to 5). **A payment that times out with no worker running is applied once the worker returns, and the order is charged once.** **Real 10-second timeouts:** three hung attempts fail the order in about 33 s. |
| Frontend | Polling interval for each status (stopped at terminal statuses, every second while a request is unanswered), countdown with clock-skew correction, which errors mean "outcome unknown", the order version sent with a seat change. |

I checked that the tests are meaningful by breaking the code on purpose in a scratch copy. Eight deliberate bugs were each caught by at least one test: no re-check under the mutex in the seat change, none in payment acceptance, no version check, seats kept after failure, seats kept after expiry, the Update timeout error not mapped, a failed charge ignored, and the version not incremented. Earlier, removing the mutex from the expiry path made both interleaving cases fail.

A worker crash in the middle of a validation attempt and a Temporal server restart are covered by the demo script rather than automated tests. The server restart was run again on the final code: a held order kept its seats and expiry time and was then paid and confirmed.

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
- Temporal terminates a workflow run after 2,000 Updates, so the flight workflow **continues-as-new once it has handled at least 500 commands**, carrying its ledger. The count is checked after each workflow task, and one task can deliver several commands, so a run may handle a few more than its budget. This is tested with a budget of 5 under concurrent load.
- Status and seat-map reads are Temporal Queries, which need a running worker. Without one the API returns **503** within 5 s, whether the query timed out or the server refused it (about 20 s after the last worker stops, it answers "no poller seen" instead of waiting). The UI keeps showing the last known status with a "can't reach the booking service" notice.
- The rules live in `Ledger`, a plain Go type, so they are unit-tested without Temporal.

### 2. Concurrency, race conditions and idempotency

| Risk | How it is handled | Proof |
|---|---|---|
| Two orders want the same seat | Seat commands are applied one at a time by the flight workflow; a hold is all-or-nothing | Ledger tests; e2e race (20 requests, 1 winner) |
| The hold timer fires while a seat change waits on the inventory | Temporal runs update handlers concurrently with the main loop, switching at every await. **One `workflow.Mutex` and one rule:** take the mutex, re-check the state, then act. Seat changes, payment acceptance and expiry all follow it. Validators only reject early. | `TestTimerFiresWhileSeatChangeInFlight`; it fails if the mutex is removed |
| Retried, duplicated or late inventory commands | Every command carries a per-order sequence number. The ledger keeps the last number and its result per order: **equal number → the stored result is returned unchanged; lower → `stale`, nothing changes.** A finished order can never hold again. The Update ID (`order-seq`) also lets Temporal deduplicate within a run; the ledger's records also cover continue-as-new. | Ledger duplicate and stale tests |
| Seat change during payment, or double payment | Payment acceptance switches the status under the mutex; anything after it gets 409 `invalid_state`. Requests that were already waiting for the mutex re-check the state when they get it. | `TestNoSeatChangeOrSecondPaymentDuringPayment` (rejected by the validator); `TestRequestsQueuedBehindSeatChange` (rejected by the re-check; it fails if either re-check is removed); e2e double payment |
| Repeated HTTP requests | A repeated seat request for the seats the order already has is a no-op that does not restart the timer. A repeated payment is rejected by the status check. A repeated create makes a second empty order, which expires on its own (see limitations). | Workflow and e2e tests |
| A delayed seat request arrives after a newer one | Every seat change names the order `version` it was based on. An older version with different seats is refused (409 `invalid_state`) and changes nothing. Before this check the late request did overwrite the newer selection and restart the timer; I confirmed that with a test before adding it. | `TestStaleSeatChangeCannotOverwriteNewerSelection`; e2e `TestLateSeatChangeIsRefused` |
| A request times out but is applied later | The API answers 504 `timeout`, which means "outcome unknown", and the client reads the status. A retry cannot double-charge (§3). | `TestTranslate` (the SDK's real timeout error); e2e `TestTimedOutPaymentIsSettledByReadingStatus` |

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
- **Failure paths always release seats:** expiry, three failed validations, overall timeout, and a failed charge. The simulated gateway cannot fail a charge, so that last path is tested with a mocked activity (`TestChargeFailureReleasesSeats`).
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
| The ledger keeps one small record per order for the flight's lifetime, and the whole ledger is passed to each new run. Temporal's 2 MB limit on a single payload is therefore the eventual ceiling on orders per flight. | Drop records of closed orders on continue-as-new after a safe delay |
| A seat change that names a stale `version` is refused rather than merged; the user re-selects. The web app sends one seat change at a time, so this only affects delayed or duplicated requests. | Enough for this flow |
| A request that times out (504) leaves the outcome unknown until the next status read | Unavoidable with a synchronous API over an asynchronous system; the status read settles it |
| Polling cost grows with users | SSE + Pub/Sub as in §8 |
| No authentication; the order ID is the access token | User accounts, and order ownership checked in the API |
| Under a burst of simultaneous requests for one flight the server still aborts and retries some Updates, which slows those requests. The stall this once caused has not recurred since the poller fix, but only on the dev server and only statistically (next section). | Verify on a real cluster; alert on workflow task schedule-to-start latency |
| Single namespace, dev server | Temporal Cloud or a self-hosted cluster, worker autoscaling, metrics and tracing (SDK interceptors) |

### Stall under a burst of requests

Found by the e2e seat race, traced to the Go SDK worker's default polling, and fixed with one worker option. Tested on the dev server only (Temporal CLI 1.10.1, server 1.32.2, Go SDK 1.52.0).

**Symptom.** With 20 requests for the same seats sent at the same instant, a flight workflow sometimes made no progress for 7 s to more than 90 s. Requests for that flight ended at the API's 15 s limit with 504. No run broke an invariant: never two holders, never a double charge.

**Observed.**

- The stalled flight's workflow task was scheduled on the worker's *normal* task queue and timed out schedule-to-start. (A worker also polls a *sticky* queue, for workflows it has cached.)
- During stalls the SDK's `temporal_num_pollers` gauge showed **0 pollers on the normal queue and 2 on the sticky queue** in 653 of 666 one-second samples. The other 13 were the moments a stall ended.
- A log of every poll call during one stall: 53 s without a poll of the normal queue, while sticky polls kept returning tasks with backlog counts of 11, 7, 2 and 6. When a sticky poll finally returned empty, the next poll went to the normal queue and received the waiting task within 2 s.
- It happens without any booking code. [`e2e/repro`](e2e/repro/stall_test.go) has one workflow with a trivial Update handler and 20 concurrent callers: no ledger, no continue-as-new. It stalled in 18 of 1,440 bursts (8.5 s to 103 s) when each caller was a workflow on the same worker that updates the entity from an activity, as an order does to a flight. With 20 goroutines updating the entity directly it did not stall (0 of 300 bursts).

**Cause.** By default a Go SDK worker has two workflow-task pollers that share both queues, and they choose the sticky queue while its last response reported a backlog (`getNextPollRequest` in the SDK's `internal_task_pollers.go`; a comment there says "a stale hint can move every poll to sticky"). Every observation above fits: both pollers stayed on the sticky queue while the flight's task waited on the normal one.

**Fix.** One worker option in [`internal/app/app.go`](internal/app/app.go): `WorkflowTaskPollerBehavior: worker.NewPollerBehaviorAutoscaling(...)`. With it the SDK runs separate pollers for the two queues, so the normal queue always has one. No workflow, activity, API or timeout changed.

**Result.** Race detector on, six test processes in parallel. The stall is timing dependent and far more frequent on a busy machine.

| | Default pollers | With the fix |
|---|---|---|
| Minimal reproduction: bursts that stalled | 18 of 1,440 | 0 of 1,440 (slowest burst 0.9 s) |
| `TestSeatRace`: runs that stalled | 4 of 48 (2 of them failed) | 0 of 240 (slowest request 1.6 s) |

`TestSeatRace` fails if any request gets no answer, so a return of the stall would be visible. These counts are strong evidence, not proof that it cannot happen.

To repeat it: `go test -race -tags repro -v ./e2e/repro/` uses the application's setting; add `REPRO_POLLERS=default` for the SDK default. Start several copies at once to load the machine.

**Not established.**

- Why the server aborts and re-admits the concurrent Updates ("workflow update was aborted"), and why the sticky queue keeps reporting a backlog. Both still happen with the fix: the abort appeared in 149 of the 240 runs, and the worker's "premature end of stream" warning in 116. They now cost a slower request, not a stall. The warning comes from a consistency check in the SDK and leaves no failed workflow task in the history.
- Whether a multi-node Temporal cluster behaves the same. The polling logic is in the SDK; the trigger is on the server.
- How often it would happen in normal operation. On an unloaded machine without the race detector the default pollers stalled in 2 of 1,050 bursts.
- Whether more shared pollers would be enough. Eight (`MaxConcurrentWorkflowTaskPollers: 8`) showed no stall in 720 bursts, but by the SDK's code they can still all move to the sticky queue, so I did not rely on that.

**Production next steps:** run the reproduction against a real cluster; report it upstream with the reproduction; alert on workflow task schedule-to-start latency, the metric that shows this problem.

### Assumptions

- **Payment retries:** the 3 payment attempts are automatic, 3 in total, each with a 10 s timeout. A timed-out attempt counts as one of them.
- **Valid codes:** any 5-digit code is valid; the 15% failure simulates an unreliable gateway. Malformed codes are rejected before any attempt.
- **Hold timer:** it starts when seats are first selected, as in step 2 of the assignment. It restarts on every real change, but not when the same seats are re-submitted. The assignment sets no limit on restarts and neither does this implementation, so a user who keeps changing seats can keep a hold indefinitely.
- **Abandoned orders:** an order with no seats closes as `EXPIRED` after the same duration. The page shows a countdown only while seats are held, so this idle limit is not displayed.
- **During payment:** the hold no longer expires once payment is accepted.
- **After the final failure:** the order fails and the user starts a new one.
