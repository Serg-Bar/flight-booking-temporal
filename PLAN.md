# Flight Booking System (Temporal) — Implementation Plan

> Status: **v3.1, implemented, then revised after an independent code review.** See README.md for how to run it, the test results and the architecture decisions. §7 lists where the build differs from this plan, including the review changes.
>
> v2 hardened the design against every failure mode the review could find and grew to about 18–20 hours. v3 goes back to the assignment as the source of truth. It keeps the fixes that protect correctness and cost little, and it moves everything speculative to a documented limitations list. Target: about 12 hours.
>
> v3.1 settles five review points without adding infrastructure: how payment idempotency is actually guaranteed (§2.2), consistent answers to duplicate inventory commands (§2.1), the timer start aligned with the assignment (§1), adaptive polling (§2.4), and a final documentation milestone (§6).

---

## 1. What the assignment asks for

| # | Requirement |
|---|---|
| R1 | Go REST server, Go Temporal workers, Temporal dev server, web app |
| R2 | At least one Temporal workflow that implements the entire order |
| R3 | Flow: create order → select N seats → review and change seats → pay with a 5-digit code → confirmation or failure |
| R4 | Seat hold of 15 minutes, released automatically, restarted when the selection changes |
| R5 | Payment check: 10 s timeout, 3 attempts, 15% simulated failure; after 3 failures the order fails with a clear message |
| R6 | The user always sees the seat timer and the order status |
| R7 | Seat inventory handled inside the system; approach left to the implementer |
| R8 | Graceful failure handling with user feedback |

**Correctness the solution must keep** (not negotiable in the simplification):

- A seat is never held or booked by two orders.
- A seat change is all-or-nothing.
- Every handled way an order ends releases its seats or books them.
- An order is charged at most once.
- Retried and duplicated operations do not corrupt state.

These are design goals. Where the implementation does not fully meet one (a forcibly terminated workflow, the simulated gateway's in-memory keys), §2.2 and §5 say so.

**Assumptions** (stated in the README):

- The 3 payment attempts are automatic, 3 in total, 10 s each.
- Any well-formed 5-digit code is accepted; the 15% failure simulates an unreliable gateway. A configurable code that always fails makes the failure path easy to demo.
- The 15-minute hold timer starts when seats are first selected, as in step 2 of the assignment ("Select N Seats → Seat Reservation Workflow starts (15min timer)"). It restarts on every real seat change. Re-submitting the same seats does not restart it.
- An order with no seats selected is closed as `EXPIRED` after the same configured duration, so abandoned orders do not run forever. The assignment does not cover this case.
- Once payment is accepted, the hold no longer expires; the seats stay with the order until payment resolves.
- After the final payment failure the order fails and the user starts a new one.
- No authentication, pricing or real payment provider.

---

## 2. Architecture

```
Browser (React)  ──REST + adaptive polling──►  API server (Go)
                                              │ Temporal client
                                              ▼
                                   Temporal dev server
                                              │
                                              ▼
                                        Worker (Go)
                                         ├─ OrderWorkflow    one per order
                                         ├─ FlightWorkflow   one per flight (seat inventory)
                                         └─ Activities       inventory calls, payment, confirmation
```

Temporal is the only durable application state store. The simulated payment gateway keeps non-durable state in worker memory. The flight list is seed data in code.

### 2.1 Seat inventory: one small workflow per flight

**Decision: keep the per-flight workflow, in a much smaller form than v2.**

| Option | Verdict |
|---|---|
| **Per-flight Temporal workflow** | **Chosen.** The flight's Update handler never blocks, so each seat command runs to completion before the next one starts and two orders cannot take the same seat. No extra infrastructure, one store, and the state is visible in the Temporal UI. The assignment lists seat inventory under "Business Rules Implemented by Temporal". |
| Postgres or SQLite | A sound alternative, but it adds a second store, a schema and setup steps, and the order workflow needs the same idempotency rules anyway. More to run and explain for no gain at this scale. |
| In-memory map in the worker | Lost on restart while order workflows continue. Not correct. |

**How it works**

- State: for each seat, `available`, `held by order X` or `booked by order X`.
- Three commands, each an Update whose handler only changes that in-memory state and never blocks:
  - `Hold(orderID, seats)` replaces the order's holds with exactly these seats, or rejects with the list of taken seats and changes nothing.
  - `Release(orderID)` frees everything the order holds.
  - `Book(orderID)` turns the order's holds into bookings.
- **Idempotency rule.** Every command carries a sequence number that the order workflow increases for each new command. Because the order workflow sends commands one at a time, a given number always means the same command. For each order the ledger keeps only the last sequence number, the result it returned, and whether the order is closed (released or booked). For a command with sequence number `n`:

  | Case | Effect |
  |---|---|
  | `n` < last | **Stale.** Nothing changes; the command is answered `stale`. This is a late attempt of an older command, and nobody is waiting for its result. |
  | `n` = last | **Duplicate.** Nothing changes; the **stored result** is returned. A retried `Hold` that got "seat taken" gets "seat taken" again, even if the seat has been freed since. |
  | `n` > last, order closed | `Hold` is rejected as `closed`; `Release` and `Book` return their earlier outcome. A finished order can never hold seats again. |
  | `n` > last | Applied, and the result is stored. |

  Duplicates therefore always get the same answer, and an old command can never overwrite newer state. The cost is one small record per order.
- The order workflow reaches the flight workflow through an activity, because a workflow cannot send an Update to another workflow directly. The activity retries until it gets a definite answer; "seat taken" is a normal result, not an error to retry.
- **Continue-as-new** once a run has handled at least 500 commands (the count is checked after each workflow task, which can deliver several). Temporal limits a workflow run to 2,000 Updates, so a long-lived flight workflow must hand its state to a fresh run. This is about ten lines because the handlers never block.
- The seat rules live in a plain Go type (`Ledger`) that the workflow wraps. That is for testability, not abstraction: the rules can be tested without Temporal.

### 2.2 Order workflow

**States:** `PENDING` → `SEATS_HELD` → `PAYMENT_PROCESSING` → `CONFIRMED` or `FAILED`. `EXPIRED` from `PENDING` or `SEATS_HELD`.

| Interaction | Type | Behaviour |
|---|---|---|
| Change seats | Update | Names the order `version` it was based on; an older version with different seats is rejected. Otherwise calls `Hold`. On success stores the seats, increments the version and restarts the 15-minute deadline. On conflict returns the taken seats; nothing changes. |
| Submit payment | Update | Checks the order has seats and has not expired, sets `PAYMENT_PROCESSING`, returns immediately. |
| Get status | Query | Status, seats, version, `expiresAt`, server time, failure reason, confirmation code. A failed or expired order reports no seats. |

**Concurrency rule.** Temporal runs handlers concurrently with the main workflow, switching whenever one of them waits. The seat-change handler waits on an activity, so without protection the timer could expire the order while a hold is in flight. One `workflow.Mutex` prevents this, with one rule:

> Take the mutex, re-check the state, then act.

The seat-change handler, the payment handler and the expiry branch all follow it. That is the whole concurrency model.

**Timer.** The workflow waits until a stored deadline. A seat change moves the deadline and the loop starts a new wait; no timer is cancelled, and an old one that fires later changes nothing. On expiry the workflow releases the seats and ends as `EXPIRED`.

**Payment sequence** (runs in the main workflow after payment is accepted):

1. `ValidatePaymentCode` activity: 10 s Start-To-Close timeout, retry policy with 3 attempts, 45 s overall limit. The 15% failure is injected here.
2. All attempts failed: release seats, status `FAILED`, reason "Payment could not be validated after 3 attempts".
3. Success: `ChargePayment` activity with the order ID as idempotency key (simulated, always succeeds). If it did fail, the order fails and the seats are released.
4. `Book` the seats. This is retried with no attempt limit; nothing can take the seats, because only this order can release them.
5. Status `CONFIRMED`, then a `SendConfirmation` activity that logs a message.

**How a duplicate charge is prevented.** An idempotency key alone proves nothing unless something enforces it. The protection comes from four layers, each closing a different window:

| Layer | Closes this window | Enforced by |
|---|---|---|
| 1. One workflow per order | Two workflows charging the same order | The workflow ID is the order ID, with a reuse policy that rejects a second start |
| 2. One accepted payment per order | Double-click or repeated `POST /payment` | The payment handler changes the status under the mutex; a second submission sees `PAYMENT_PROCESSING` and is rejected with 409 |
| 3. Charge is scheduled once per workflow | Replay after a worker restart re-running a completed charge | Temporal records the completed activity's result in history; replay reuses it and never calls the gateway again |
| 4. Gateway deduplicates by key | An attempt that charged but whose completion was never recorded (timeout, or the worker died after the call), followed by a retry. After a timeout the two attempts can even run at the same time. | The simulated gateway does an atomic check-and-insert on a map keyed by order ID, under a `sync.Mutex`. A repeat returns the original charge ID and creates no new charge. |

**What layer 4 does not cover in the simulation.** Its map lives in worker memory. It covers retries and concurrent attempts within one worker process, but not a worker crash between the gateway call and the completion being recorded, and not a retry that runs in a second worker process. So the simulation does not guarantee at most one charge across worker crashes or several workers. A real provider stores idempotency keys durably on its side, which closes that window. The README states this limitation. A test asserts that concurrent and repeated charges with one key produce exactly one charge.

### 2.3 REST API

| Method & path | Purpose | Responses |
|---|---|---|
| `GET /api/flights` | List flights | 200 |
| `GET /api/flights/{id}/seats?orderId=` | Seat map | 200, 404, 503 |
| `POST /api/orders` `{flightId}` | Create order | 201, 422 |
| `GET /api/orders/{id}` | Status snapshot | 200, 404, 503 |
| `PUT /api/orders/{id}/seats` `{seats, version}` | Change seats | 200, 409 (seat taken, wrong state, or stale version), 422, 503, 504 |
| `POST /api/orders/{id}/payment` `{code}` | Submit payment | 202, 409 (wrong state), 422 (bad code), 503, 504 |

- Go standard `net/http`. Handlers depend on a five-method interface backed by the Temporal client, so they can be tested with a fake.
- 504 means the change was sent but not answered in time. It may still be applied, so the client reads the order status instead of treating it as a failure. `version` was added after the code review (see the README).
- The API validates input (`^\d{5}$`, seat IDs exist, no duplicates, 1 to a maximum count) before calling Temporal.
- Errors use one shape: `{error: {code, message}}`.

### 2.4 Web app

- React, TypeScript, Vite, TanStack Query. One page with three views: pick a flight, seat map with review and payment, final status.
- **Adaptive polling.** How often the page polls the order depends on what can change:

  | Order status | Polling | Reason |
  |---|---|---|
  | `PENDING`, `SEATS_HELD` | Every 5 s, plus one refetch scheduled just after `expiresAt` | Only the user's own actions or expiry change the order, and expiry time is known in advance |
  | `PAYMENT_PROCESSING` | Every 1 s | The result arrives within seconds and the user is waiting for it |
  | `CONFIRMED`, `FAILED`, `EXPIRED` | **Stopped** | Terminal states never change |

  Polling also pauses while the tab is hidden and refetches when it regains focus (TanStack Query defaults). The seat map refreshes every 5 s while seats can still be chosen, and stops once payment starts.
- The countdown runs in the browser from `expiresAt` and the server time, so it is smooth and tolerates clock differences without extra requests.
- A seat conflict highlights the taken seats and refreshes the seat map.

### 2.5 Running it

- `make temporal`, `make worker`, `make api`, `make web`.
- The dev server is started with `--db-filename`, so workflows survive a server restart. Without that flag `start-dev` loses everything when it stops.
- Configurable: hold duration, failure rate, the always-fail code. A 2-minute hold makes the expiry demo practical.

---

## 3. Testing

Focused on the business rules and the failures that matter. All Go tests run with `-race`.

| Level | Tests |
|---|---|
| **`Ledger`** (plain Go) | Hold succeeds; conflict rejects and changes nothing; changing a selection frees the dropped seats; release; book. **Duplicates:** a repeated command returns its stored result, including a repeated "seat taken" after the seat was freed. **Stale:** an older command after a newer one changes nothing. **Closed:** a hold after release or booking is rejected. |
| **Payment gateway** | Concurrent and repeated charges with one key produce exactly one charge and the same charge ID. |
| **`OrderWorkflow`** (Temporal test environment, time skipped) | Happy path to `CONFIRMED`. Hold expires and seats are released. A seat change restarts the timer; the same seats do not. Payment fails 3 times → `FAILED`, seats released. Payment succeeds on a retry. The timer starts at the first seat selection, and an order with no seats expires. **Timer fires while a seat change is in flight.** Seat change rejected during payment; payment rejected after expiry. |
| **`FlightWorkflow`** | Continue-as-new keeps the seat state. |
| **End to end** (real dev server started from the test) | Full happy path through the HTTP API. **Seat race:** many concurrent requests for one seat, exactly one wins. |
| **API handlers** | Status-code mapping and input validation with a fake service. |
| **Frontend** | Countdown calculation; polling interval for each status, including stopped at terminal statuses. |

**Demo script in the README** instead of automated tests: stop the worker during payment and restart it to show the order completing; let a hold expire; force a payment failure with the always-fail code.

One uncertainty: I have not confirmed how the test environment holds an activity "in flight" so the timer can interleave with it. If it cannot, that case moves to the end-to-end test.

---

## 4. What changed from v2

### Removed, and why

| Removed | Reason |
|---|---|
| **Leases on holds** and the separate "lock for payment" command | They protected against an operator terminating an order workflow. That is an operations scenario, not an assignment requirement. Without leases only the order can release its seats, so the lock is not needed either. |
| **Stored result per command** in the inventory | Replaced by the single counter rule in §2.1, which gives the same safety with no extra state. |
| **Payment attempts as a workflow loop** | Temporal's retry policy does exactly what the assignment describes. The cost is that the UI shows "Processing payment" without "attempt 2 of 3". |
| **Void / refund path** | The simulated charge never fails. Documented as what production needs. |
| **Encryption of the payment code** | The code is simulated. Key management would add setup steps and code for no demonstrable benefit. The code is still kept out of logs, queries and error messages. Documented as a limitation with the fix (a Temporal Payload Codec). |
| **`Idempotency-Key` headers and `expectedVersion`** | A repeated "create order" makes an empty order that expires by itself. A repeated payment is rejected by the status check. The core idempotency is kept without extra API surface. **Revised after the review:** a repeated seat request is harmless, but a *delayed* one was shown to overwrite a newer selection, so a `version` on seat changes was added back (§7). |
| **`Inventory` interface for a future Postgres adapter** | Speculative. |
| **Maximum order lifetime, pruning of old inventory records, self-healing start of flight workflows** | Speculative. |
| **Randomized model test, replay test, history inspection, automated worker-restart and server-restart tests** | Replaced by focused tests and a demo script. |
| **Separate spike milestone** | One open question remains; it is noted in §3. |

### Retained, and why

| Retained | Reason |
|---|---|
| Per-flight workflow with non-blocking handlers | The simplest way to guarantee no double booking with no extra infrastructure. |
| The counter rule for inventory commands | A few lines that make retries and duplicates safe. Activities can run more than once, so this is required. |
| One mutex in the order workflow | Without it the timer can interleave with a seat change and leak seats. This is the documented Temporal pattern and is about six lines. |
| Seats stay held during payment; book after charge with unlimited retries | A paid order must always get its seats. |
| Charge idempotency key | Prevents a double charge on retry. |
| Overall limit on the payment activity | One line. Without it "processing" has no upper bound when the queue is slow. |
| Continue-as-new in the flight workflow | Temporal limits a run to 2,000 Updates. A reviewer who knows Temporal will look for this. |
| `--db-filename` | One flag. |

---

## 5. Limitations and future improvements (for the README)

- **Payment code in workflow history.** It is stored unencrypted and visible in the Temporal UI. Production fix: a Payload Codec.
- **Terminated workflows.** If an operator terminates an order workflow, its seats stay held. If a flight workflow is terminated, its inventory is lost. Production fix: hold leases that cannot lapse during payment or while a charge outcome is unknown, or inventory in a database.
- **No payment progress detail.** The UI does not show which attempt is running.
- **Ambiguous charge.** A real gateway can time out after charging. Production fix: reconcile the outcome with the provider first, then void, refund or release the seats.
- **Duplicate "create order" requests** create an extra empty order that expires.
- **Reads need a worker.** Status and seat-map queries fail while no worker is running.
- **Scale.** One workflow per flight handles commands one at a time. That is fine here. At higher scale, measured throughput, query requirements, data retention or operational constraints would decide whether inventory moves to a transactional database.
- **Possible additions:** server-sent events instead of polling, order cancellation, authentication, docker-compose.

---

## 6. Milestones

| # | Milestone | Estimate |
|---|---|---|
| 1 | Skeleton: Go module, config, seed flights, Temporal wiring, Makefile | 0.5 h |
| 2 | `Ledger` and `FlightWorkflow` with tests | 2 h |
| 3 | `OrderWorkflow`, activities and workflow tests | 3.5 h |
| 4 | REST API with handler tests | 1.5 h |
| 5 | Web app | 3 h |
| 6 | End-to-end tests and the run and demo sections of the README | 1.5 h |
| 7 | **Documentation:** README section "Architecture Decisions, Trade-offs, and Production Considerations" (below) | 1 h |

Total: about 13 hours.

**Milestone 7 — documentation, done after implementation and testing.** A concise README section titled **Architecture Decisions, Trade-offs, and Production Considerations**. For each major decision it gives the rationale, the alternatives and the trade-offs, and it separates what is implemented from what is future work. Every claim must match the final code and the test results. It covers:

- Why adaptive polling was chosen over SSE and WebSockets, how the polling rate follows the order status, and that polling stops at a terminal status.
- Why the countdown runs in the browser from the server's expiry timestamp.
- Why Redis Pub/Sub, Kafka, RabbitMQ and other messaging infrastructure were left out.
- How the system could become event-driven at production scale (SSE, Redis Pub/Sub, a durable broker), and how a Transactional Outbox would make event delivery reliable.
- How concurrency, race conditions, idempotency, duplicate payments and failure recovery are handled.
- Why Temporal is the durable state store, and why seat inventory is a per-flight workflow.
- Known limitations, scalability, and production improvements.
- Which decisions were made deliberately to avoid overengineering (KISS, YAGNI).

This milestone does not add implementation scope.

**Layout:** `cmd/api`, `cmd/worker`, `internal/{catalog, inventory, order, payment, api, app, config}`, `e2e/`, `web/`.

---

## 7. Implementation notes (where the build differs from this plan)

- **The real 10-second timeout is tested end to end, not in the workflow tests.** The Temporal test environment measures `StartToCloseTimeout` on the wall clock, while mocked delays use the workflow clock, so a mocked slow attempt never times out. `e2e/TestPaymentAttemptTimeout` uses real hung attempts instead (about 33 s).
- **"Timer fires while a seat change is in flight" runs in the workflow test environment.** A mocked activity's `After` delay uses the workflow clock, which settled the open question in §3. Removing the mutex makes both variants of that test fail.
- **Two small additions from manual failure testing:**
  - Status reads are bounded at 5 s and return 503 when no worker answers (they used to take about 9 s and return a generic 500). The UI keeps showing the last known status with a notice.
  - A payment that runs out its 45 s overall limit now reports "could not be validated in time" rather than "after 3 attempts".
- **Minimum Go version is 1.26,** required by the Temporal Go SDK v1.52.

**Changes after the independent code review** (details and evidence are in the README):

- **Timeouts are reported as "outcome unknown".** A seat change or payment that gets no answer in 15 s returns 504 `timeout` (it used to surface as 500). The web app shows a neutral notice and reads the order status until it settles. Reads with no worker return 503 in both forms the server uses.
- **`version` on seat changes.** A delayed seat request based on an older version is refused, so it cannot undo a newer selection or restart the timer.
- **Failed and expired orders report no seats.**
- **Worker poller setting.** Under a burst of Updates the SDK's default workflow-task pollers could leave a flight workflow's task unpolled for over a minute. The worker now uses separate pollers for its normal and sticky queues (`internal/app`). A minimal reproduction is in `e2e/repro`, and the investigation is in `docs/debugging.md`.
- **Tests added:** requests queued behind a seat change, a late seat change, a failed charge, the SDK's real timeout and "no poller" errors, a payment that times out with the worker stopped, and a strict seat-race test that fails if any request goes unanswered.
- **`make test` and `make build` install frontend dependencies** on a fresh clone.

