# Code walkthrough

A guide to the code as it is: what each part does, why it is built that way, what was considered instead, and what would break without it. The [README](../README.md) is the summary; this document is the detail behind it.

Line numbers refer to the commit this document was written against. Everything described here is implemented unless a paragraph is marked **Not implemented**.

**Contents**

1. [The system in one page](#1-the-system-in-one-page)
2. [Packages and files](#2-packages-and-files)
3. [Runtime flows](#3-runtime-flows)
4. [Concurrency and distributed-system correctness](#4-concurrency-and-distributed-system-correctness)
5. [Temporal specifics](#5-temporal-specifics)
6. [Errors and recovery](#6-errors-and-recovery)
7. [Design patterns: what is really there](#7-design-patterns-what-is-really-there)
8. [Could PostgreSQL replace the inventory?](#8-could-postgresql-replace-the-inventory)
9. [SOLID and clean code](#9-solid-and-clean-code)
10. [Testing strategy and gaps](#10-testing-strategy-and-gaps)
11. [Limitations and production evolution](#11-limitations-and-production-evolution)

---

## 1. The system in one page

Three processes and a browser:

| Process | Entry point | Role |
|---|---|---|
| Temporal dev server | `make temporal` | Stores workflow histories (SQLite file), fires timers, dispatches tasks. Runs no application code. |
| Worker | [`cmd/worker/main.go`](../cmd/worker/main.go) | Runs all workflow and activity code. Holds the simulated payment gateway in memory. |
| API | [`cmd/api/main.go`](../cmd/api/main.go) | Stateless HTTP server. Translates REST calls into Temporal start, Update and Query calls. |
| Web app | [`web/src/main.tsx`](../web/src/main.tsx) | React app. Polls the API and shows a local countdown. |

Temporal is the only durable application state store, so there is no database to run. The simulated payment gateway keeps separate, non-durable state in worker memory. A single store does not remove inconsistency, though: the two kinds of workflow below are independent, can disagree for a while, and are brought back into agreement only by the order's own retries ([section 4](#what-temporal-guarantees-and-what-it-does-not)). Two kinds of workflow hold all durable state:

- **`OrderWorkflow`**, one per order, ID `order-<uuid>`. It runs the order from creation to a terminal status.
- **`FlightWorkflow`**, one per flight, ID `flight-<id>`. It never ends; it holds the flight's seat inventory.

### Who owns which state

| State | Owner (the only writer) | Where it is stored | How others read it |
|---|---|---|---|
| Order status, seats, `version`, hold deadline, failure reason, confirmation code | `OrderWorkflow` ([`order` struct](../internal/order/workflow.go#L51)) | That workflow's event history | Query `status` |
| Seat states of a flight; last command per order | `FlightWorkflow` ([`Ledger`](../internal/inventory/ledger.go#L72)) | That workflow's event history; passed as input on continue-as-new | Query `seats` |
| Payment code | `OrderWorkflow`, until validation returns ([`workflow.go:249`](../internal/order/workflow.go#L249)) | Event history (Update argument, activity input), unencrypted | Never returned |
| Charges and idempotency keys | Simulated [`Gateway`](../internal/payment/gateway.go#L18) | Memory of one worker process | Tests only |
| Flight catalogue | [`catalog`](../internal/catalog/catalog.go#L41) | Compiled into the binary | `catalog.All`, `catalog.Get` |
| Current order ID, selected seats, typed code | Browser | URL hash and React state | — |

### Package dependencies

Arrows mean "imports". `payment`, `catalog` and `config` import nothing from the project and nothing from Temporal.

```mermaid
flowchart TD
    web["web: React app"]
    cmdapi["cmd/api"]
    cmdworker["cmd/worker"]
    api["internal/api<br/>handlers, Service, TemporalService"]
    app["internal/app<br/>Dial, NewWorker, StartFlights"]
    order["internal/order<br/>OrderWorkflow, payment activities"]
    inventory["internal/inventory<br/>Ledger, FlightWorkflow, inventory activity"]
    payment["internal/payment<br/>simulated Gateway"]
    catalog["internal/catalog<br/>seed flights"]
    config["internal/config<br/>environment variables"]

    web -.->|"HTTP /api"| api
    cmdapi --> api
    cmdapi --> app
    cmdapi --> config
    cmdworker --> app
    cmdworker --> config
    cmdworker --> payment
    api --> order
    api --> inventory
    api --> catalog
    app --> order
    app --> inventory
    app --> payment
    app --> catalog
    app --> config
    order --> inventory
    order --> payment
```

The direction is one-way: `cmd` → `api`/`app` → `order` → `inventory`, with no cycles. The domain rules (`Ledger`, `Gateway`) sit at the bottom and are plain Go. What the diagram also shows honestly: `order` imports the concrete `inventory` and `payment` packages. There is no interface between them (see [section 7](#7-design-patterns-what-is-really-there)).

### Wiring

Dependencies are passed by hand in two `run` functions. There is no container and no global state apart from the static catalogue.

```go
// cmd/worker/main.go:39-45
if err := app.StartFlights(ctx, c, config.TaskQueue, cfg.FlightUpdateBudget); err != nil {
    return err
}
gateway := payment.NewGateway(cfg.PaymentFailureRate, cfg.PaymentAlwaysFailCode, cfg.PaymentLatency, uint64(time.Now().UnixNano()))
return app.NewWorker(c, config.TaskQueue, gateway).Run(worker.InterruptCh())
```

```go
// internal/app/app.go:37-46
func NewWorker(c client.Client, taskQueue string, gateway *payment.Gateway) worker.Worker {
    w := worker.New(c, taskQueue, worker.Options{
        WorkflowTaskPollerBehavior: worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{}),
    })
    w.RegisterWorkflow(order.OrderWorkflow)
    w.RegisterWorkflow(inventory.FlightWorkflow)
    w.RegisterActivity(&inventory.Activities{Client: c})
    w.RegisterActivity(&order.Activities{Gateway: gateway})
    return w
}
```

- One task queue, `flight-booking` ([`config.go:12`](../internal/config/config.go#L12)), for both workflows and all activities.
- `NewWorker` is shared by `cmd/worker` and the end-to-end tests, so the tests run the same registration and the same poller option as production.
- The poller option is the fix for the stall described in [debugging.md](debugging.md). Removing it brings the stall back.
- `StartFlights` uses the conflict policy *use existing* ([`inventory/workflow.go:84`](../internal/inventory/workflow.go#L84)), so every worker start is safe to repeat.

---

## 2. Packages and files

### `cmd/api`, `cmd/worker`

Both follow the same shape: `main` builds a logger and calls `run() error`, so every failure path returns an error instead of calling `os.Exit` in the middle.

| File | What to know |
|---|---|
| [`cmd/api/main.go:27`](../cmd/api/main.go#L27) `run` | Loads config, dials Temporal, builds `api.TemporalService`, serves `api.NewHandler`. `ReadHeaderTimeout` of 5 s; graceful shutdown on SIGINT/SIGTERM. |
| [`cmd/worker/main.go:26`](../cmd/worker/main.go#L26) `run` | Loads config, dials Temporal, starts the flight workflows (30 s limit), builds the gateway, runs the worker until interrupted. |

### `internal/config`

[`Load`](../internal/config/config.go#L34) reads eight environment variables with defaults and validates them. The task queue name is a constant, not configuration, because the API and worker must agree on it. There are no tests for this package.

### `internal/catalog`

Three hard-coded flights ([`catalog.go:41`](../internal/catalog/catalog.go#L41)) and helpers to list seat IDs. It is a static lookup, not a repository: nothing is stored or changed. The API uses it to validate seat IDs before calling Temporal; the worker uses it to seed each flight's ledger.

### `internal/inventory`

| Symbol | Purpose |
|---|---|
| [`Command`](../internal/inventory/ledger.go#L39) `{OrderID, Seq, Kind, Seats}` | A seat request from an order: `hold`, `release` or `book`. `Seq` is the order's own counter. |
| [`Result`](../internal/inventory/ledger.go#L58) `{Outcome, Seats}` | `ok`, `conflict`, `invalid`, `closed` or `stale`. Business outcomes are values, not errors. |
| [`Ledger`](../internal/inventory/ledger.go#L72) | Seat map plus one `OrderRecord` per order. Plain Go, no Temporal import, no I/O. |
| [`Ledger.Apply`](../internal/inventory/ledger.go#L93) | The only way to change a ledger. Handles duplicates and stale commands. |
| [`Ledger.hold`](../internal/inventory/ledger.go#L128) | Replaces an order's seats, all or nothing. |
| [`FlightWorkflow`](../internal/inventory/workflow.go#L36) | Wraps a ledger in a workflow: one Update handler, one Query handler, continue-as-new. |
| [`Activities.ApplyInventoryCommand`](../internal/inventory/workflow.go#L108) | Sends a command to a flight workflow as an Update. This is how an order reaches a flight. |
| [`StartFlight`](../internal/inventory/workflow.go#L80), [`SeatMap`](../internal/inventory/workflow.go#L129) | Client helpers: start the entity workflow, query its seats. |

The heart of the package is `Apply`:

```go
// internal/inventory/ledger.go:93-125
func (l *Ledger) Apply(cmd Command) Result {
    rec := l.Orders[cmd.OrderID]
    if cmd.Seq < rec.LastSeq {
        return Result{Outcome: OutcomeStale}      // older than what was already applied
    }
    if cmd.Seq == rec.LastSeq && rec.LastSeq > 0 {
        return rec.LastResult                      // duplicate: same answer as the first time
    }
    ...
    rec.LastSeq = cmd.Seq
    rec.LastResult = res
    l.Orders[cmd.OrderID] = rec
    return res
}
```

- **Why store the result, not just the number.** A retried `hold` must get the same answer as the original. If the first attempt answered "conflict" and the seat was freed before the retry arrived, re-running the command would answer "ok" and the two attempts would disagree. `TestDuplicateReturnsStoredResult` in [`ledger_test.go`](../internal/inventory/ledger_test.go) covers exactly this.
- **Why `Closed`.** After `release` or `book`, a later `hold` from the same order is refused ([`ledger.go:105`](../internal/inventory/ledger.go#L105)). A finished order cannot hold seats again while its record is kept (see [pruning](#pruning-the-ledgers-order-records)).
- **Why plain Go.** The seat rules are testable without Temporal (8 tests, milliseconds), and the same type is reused as the fake inventory in the order workflow tests.

### `internal/order`

| Symbol | Purpose |
|---|---|
| [`Status`](../internal/order/types.go#L12) | `PENDING`, `SEATS_HELD`, `PAYMENT_PROCESSING`, `CONFIRMED`, `FAILED`, `EXPIRED`. |
| [`Snapshot`](../internal/order/types.go#L62) | What a client sees. Never contains the payment code. |
| [`OrderWorkflow`](../internal/order/workflow.go#L70) | Registers handlers, then runs the main loop: wait for the deadline or a payment. |
| [`order.setSeats`](../internal/order/workflow.go#L129) | Update handler: hold seats through the inventory. |
| [`order.submitPayment`](../internal/order/workflow.go#L169) | Update handler: accept the code and switch to `PAYMENT_PROCESSING`. |
| [`order.checkSeatChange`](../internal/order/workflow.go#L183), [`checkPayment`](../internal/order/workflow.go#L203) | Guards. Used twice each: as the Update validator and again under the mutex. |
| [`order.expireIfDue`](../internal/order/workflow.go#L221) | Expiry, under the mutex. |
| [`order.pay`](../internal/order/workflow.go#L244) | Validate, charge, book, confirm. |
| [`order.inventory`](../internal/order/workflow.go#L297) | Sends the next sequenced command to the flight. |
| [`Activities`](../internal/order/activities.go#L13) | `ValidatePayment`, `ChargePayment`, `SendConfirmation`. Thin wrappers over the gateway and the logger. |

The four activity option sets at the top of [`workflow.go`](../internal/order/workflow.go#L19) encode four different retry decisions:

| Activity | Timeouts | Attempts | Why |
|---|---|---|---|
| `ApplyInventoryCommand` | 10 s per attempt | Unlimited, backoff 1 s → 10 s | Safe to repeat. Giving up would leave the order and the flight disagreeing. |
| `ValidatePayment` | 10 s per attempt, 45 s overall | 3 | The assignment's rule. The overall limit also bounds waiting for a worker. |
| `ChargePayment` | 10 s per attempt | 5 | Idempotent by key. Bounded, so a broken gateway fails the order instead of hanging it. |
| `SendConfirmation` | 10 s per attempt | 3 | Best effort. The booking stands whether or not it is sent. |

### `internal/payment`

[`Gateway`](../internal/payment/gateway.go#L18) simulates an external provider. `Validate` sleeps a random time up to `PAYMENT_LATENCY`, honours cancellation, and fails at the configured rate or for the always-fail code. `Charge` is a check-and-insert under a `sync.Mutex`:

```go
// internal/payment/gateway.go:74-82
g.mu.Lock()
defer g.mu.Unlock()
if id, ok := g.charges[idempotencyKey]; ok {
    return id, nil
}
g.created++
id := fmt.Sprintf("ch_%06d", g.created)
g.charges[idempotencyKey] = id
```

This is a real mutex, not `workflow.Mutex`, because activities run on ordinary goroutines and several can call the gateway at once.

### `internal/api`

| Symbol | Purpose |
|---|---|
| [`Service`](../internal/api/service.go#L47) | The five operations the handlers need. The only interface in the project. |
| [`TemporalService`](../internal/api/service.go#L58) | Implements `Service` with a Temporal client. |
| [`TemporalService.update`](../internal/api/service.go#L104) | Sends an Update and waits for completion. Turns "workflow already finished" into "the order is already X". |
| [`translate`](../internal/api/service.go#L146), [`translateRead`](../internal/api/service.go#L135) | Map Temporal and SDK errors to the service's own error types. |
| [`NewHandler`](../internal/api/handlers.go#L34) | Six routes on the standard `http.ServeMux` (Go 1.22 method patterns). No framework. |
| [`writeError`](../internal/api/handlers.go#L228) | Maps service errors to status codes and a JSON error body. |

Handlers validate input before calling Temporal (UUID order ID, known flight, known seats, 5-digit code, 64 KiB body limit, unknown JSON fields refused). The workflow validates again, because the API is not the only possible client of a workflow.

### `internal/app`

Three functions shared by the commands and the end-to-end tests: [`Dial`](../internal/app/app.go#L21), [`NewWorker`](../internal/app/app.go#L37), [`StartFlights`](../internal/app/app.go#L49).

### `web/src`

| File | Purpose |
|---|---|
| [`api.ts`](../web/src/api.ts) | Typed `fetch` wrapper, `ApiError`, and [`outcomeUnknown`](../web/src/api.ts#L58): any error that is not a 4xx may still have been applied. |
| [`polling.ts`](../web/src/polling.ts) | Pure functions: poll interval per status, countdown arithmetic with clock-skew correction. Kept free of React so they can be unit tested. |
| [`hooks.ts`](../web/src/hooks.ts) | `useOrder` (polling + one refetch just after expiry), `useSeats`, `useCountdown`. |
| [`App.tsx`](../web/src/App.tsx) | Flight list; keeps the current order in the URL hash so a reload returns to it. |
| [`OrderView.tsx`](../web/src/OrderView.tsx) | Seat map, countdown, payment form, messages. Two mutations: hold seats, pay. |

Server state lives in TanStack Query's cache; only UI state (selected seats, typed code, messages) is in `useState`. The TypeScript types and the list of terminal statuses are written by hand to match the Go types ([`polling.ts:4`](../web/src/polling.ts#L4) mirrors [`types.go:24`](../internal/order/types.go#L24)); nothing generates or checks that match.

---

## 3. Runtime flows

### A. Create an order

1. The browser calls `POST /api/orders {flightId}` ([`api.ts:85`](../web/src/api.ts#L85)).
2. [`createOrder`](../internal/api/handlers.go#L91) checks the flight exists (422 otherwise) and calls [`TemporalService.CreateOrder`](../internal/api/service.go#L71).
3. `CreateOrder` generates a UUID and starts `OrderWorkflow` with ID `order-<uuid>` and reuse policy *reject duplicate*. It returns a `PENDING` snapshot built locally; it does not wait for a worker.
4. When a worker picks up the first task, the workflow sets `status = PENDING` and `deadline = now + HoldDuration` ([`workflow.go:71-76`](../internal/order/workflow.go#L71)). Before any seats, that deadline is an idle expiry.

`HoldDuration` is read by the API and passed as workflow input, so it is fixed per order at creation. **Failure path:** Temporal unreachable → 503. A repeated request creates a second empty order, which expires by itself.

### B. Reserve seats, and C. two users want the same seat

```mermaid
sequenceDiagram
    autonumber
    participant UI as Browser
    participant API as API
    participant O as OrderWorkflow
    participant A as ApplyInventoryCommand activity
    participant F as FlightWorkflow

    UI->>API: PUT /orders/id/seats, seats and version
    API->>O: Query status, to learn the flight
    API->>API: validate seat IDs against the catalogue
    API->>O: Update setSeats, wait up to 15 s
    O->>O: validator checkSeatChange
    O->>O: lock mutex, re-check, seq = seq + 1
    O->>A: schedule activity with Command hold
    A->>F: Update apply, UpdateID is orderID-seq
    F->>F: Ledger.Apply, runs without interruption
    alt all seats free
        F-->>A: Result ok
        A-->>O: ok
        O->>O: seats, version + 1, SEATS_HELD, new deadline
        O-->>API: Snapshot
        API-->>UI: 200 with expiresAt and serverTime
    else a seat belongs to another order
        F-->>A: Result conflict with the taken seats
        A-->>O: conflict
        O-->>API: ApplicationError SeatConflict
        API-->>UI: 409 seat_conflict with seats
    end
```

Code path: [`handlers.setSeats`](../internal/api/handlers.go#L123) → [`TemporalService.update`](../internal/api/service.go#L104) → [`order.setSeats`](../internal/order/workflow.go#L129) → [`order.inventory`](../internal/order/workflow.go#L297) → [`ApplyInventoryCommand`](../internal/inventory/workflow.go#L108) → [`FlightWorkflow` handler](../internal/inventory/workflow.go#L47) → [`Ledger.Apply`](../internal/inventory/ledger.go#L93) → [`Ledger.hold`](../internal/inventory/ledger.go#L128).

**Why two users cannot both win.** Each order runs its own activity, but both Updates arrive at the same `FlightWorkflow` run. Its handler is this:

```go
// internal/inventory/workflow.go:47-50
func(ctx workflow.Context, cmd Command) (Result, error) {
    handled++
    return ledger.Apply(cmd), nil
},
```

It has no blocking call, so nothing else in that workflow can run between its first and last line ([section 4](#4-concurrency-and-distributed-system-correctness)). The first command marks the seats held; the second finds them held by another order and returns `conflict` without changing anything ([`ledger.go:138-147`](../internal/inventory/ledger.go#L138)).

**All or nothing.** `hold` checks every requested seat first and writes only if all are free or already the caller's. A conflict on one seat leaves the order's previous seats untouched (`TestSeatConflictKeepsPreviousSelection`).

**Failure paths.**

- No answer within 15 s ([`handlers.go:24`](../internal/api/handlers.go#L24)) → 504 `timeout`. The Update may still be applied later; the browser reads the order until it settles.
- The flight workflow is switching runs or the worker is busy → the activity fails with a transport error and is retried, with no attempt limit, for as long as the order workflow is running; the user waits longer.
- Unknown seat → 422 from the API, before Temporal is involved.

### D. Changing seats

The same path as B, with three additions in [`order.setSeats`](../internal/order/workflow.go#L129) and [`checkSeatChange`](../internal/order/workflow.go#L183):

- **Same seats again** → returned as a no-op before any inventory call; the timer keeps running ([`workflow.go:139`](../internal/order/workflow.go#L139)).
- **Different seats** → `hold` frees the dropped seats and holds the new ones in one step ([`ledger.go:149-156`](../internal/inventory/ledger.go#L149)). On success the deadline moves to now + hold duration ([`workflow.go:152`](../internal/order/workflow.go#L152)).
- **Out-of-date request** → refused:

```go
// internal/order/workflow.go:197-199
if version != o.version && !slices.Equal(seats, o.seats) {
    return stateError("the seat selection has changed since this request was made; refresh and try again")
}
```

`version` counts applied seat changes. The browser sends the version it last saw ([`OrderView.tsx:75`](../web/src/OrderView.tsx#L75)). Without this check a delayed or duplicated request could undo a newer selection and restart the timer.

### E. Successful payment, and F. failed payment

```mermaid
sequenceDiagram
    autonumber
    participant UI as Browser
    participant API as API
    participant O as OrderWorkflow
    participant P as Payment activities
    participant G as Simulated gateway
    participant F as FlightWorkflow

    UI->>API: POST /orders/id/payment with code
    API->>O: Update submitPayment
    O->>O: lock mutex, re-check, status PAYMENT_PROCESSING
    O-->>API: Snapshot
    API-->>UI: 202 Accepted
    Note over UI,API: the browser now polls every second
    O->>P: ValidatePayment, 10 s per attempt, 3 attempts, 45 s overall
    P->>G: Validate
    alt validation succeeds
        G-->>P: ok
        P-->>O: ok
        O->>P: ChargePayment, key is the order ID
        P->>G: Charge
        G-->>P: charge ID
        P-->>O: charge ID
        O->>F: Command book, through the inventory activity
        F-->>O: ok
        O->>O: status CONFIRMED, confirmation code
        O->>P: SendConfirmation, best effort
    else three attempts fail, or 45 s pass
        P-->>O: activity error
        O->>O: status FAILED, reason, seats cleared
        O->>F: Command release, through the inventory activity
        F-->>O: ok
    end
    UI->>API: GET /orders/id
    API-->>UI: CONFIRMED or FAILED
```

Code path: [`handlers.submitPayment`](../internal/api/handlers.go#L157) → [`order.submitPayment`](../internal/order/workflow.go#L169) → main loop ([`workflow.go:97-118`](../internal/order/workflow.go#L97)) → [`order.pay`](../internal/order/workflow.go#L244).

The handler only accepts the payment. The work runs in the workflow's main function, so the HTTP request returns at once with 202 and the page polls.

```go
// internal/order/workflow.go:175-180  (under the mutex)
if err := o.checkPayment(ctx, code); err != nil {
    return o.snapshot(), err
}
o.status = StatusPaymentProcessing
o.code = code
return o.snapshot(), nil
```

- **The timer stops** because the main loop only waits while the status is `PENDING` or `SEATS_HELD` ([`workflow.go:97`](../internal/order/workflow.go#L97)). The order therefore does not expire its seats mid-payment.
- **A second payment or a seat change is refused** from this point: both guards reject `PAYMENT_PROCESSING`.
- **The code is cleared** from workflow state as soon as validation returns ([`workflow.go:249`](../internal/order/workflow.go#L249)). It remains in the event history.
- **Failure reasons** are distinct: three failed attempts ([`workflow.go:252`](../internal/order/workflow.go#L252)), the 45 s limit ([`workflow.go:254-257`](../internal/order/workflow.go#L254)), or a failed charge ([`workflow.go:265`](../internal/order/workflow.go#L265)). All three go through [`fail`](../internal/order/workflow.go#L288), which sends `release`.
- **After a successful charge** the only step left is `book`. By design it should fail only for infrastructure reasons, because only this order can release its own holds, so it has no attempt limit. If the workflow is terminated in this window, the charge stands and the seats stay held, not booked.

### G. Expiry

The main loop is a wait on a stored deadline:

```go
// internal/order/workflow.go:97-112
for o.status == StatusPending || o.status == StatusSeatsHeld {
    deadline := o.deadline
    if remaining := deadline.Sub(workflow.Now(ctx)); remaining > 0 {
        if _, err := workflow.AwaitWithTimeout(ctx, remaining, func() bool {
            return o.status == StatusPaymentProcessing || !o.deadline.Equal(deadline)
        }); err != nil {
            return o.snapshot(), err
        }
    }
    if o.status == StatusPaymentProcessing || !o.deadline.Equal(deadline) {
        continue
    }
    if err := o.expireIfDue(ctx); err != nil {
        return o.snapshot(), err
    }
}
```

The wait ends for one of three reasons: the deadline passed, a seat change moved the deadline (loop again with the new one), or a payment was accepted (leave the loop). Each wait starts one Temporal timer. With this SDK version's defaults, a wait that ends early does not cancel its timer: the old timer fires later, wakes the workflow, and changes nothing.

On a timeout, [`expireIfDue`](../internal/order/workflow.go#L221) takes the mutex, checks again that the order is still unpaid and past its deadline, sets `EXPIRED`, clears the seats and sends `release`. An order that never selected seats expires without sending a command.

**The race this handles:** the deadline passes while a seat change is waiting for the inventory.

```mermaid
sequenceDiagram
    participant H as setSeats handler
    participant M as Main loop
    participant F as FlightWorkflow

    H->>H: lock mutex at 15:50, deadline is 16:00
    H->>F: Command hold, slow
    Note over M: 16:00, the timer fires
    M->>M: expireIfDue waits for the mutex
    F-->>H: ok at 17:50
    H->>H: new seats, deadline moves to 32:50, unlock
    M->>M: gets the mutex, re-checks, deadline not reached
    M->>M: back to waiting, order still SEATS_HELD
```

Without the mutex the main loop would expire the order and send `release` while the `hold` was still in flight, and the handler would then set `SEATS_HELD` on an expired order. [`TestTimerFiresWhileSeatChangeInFlight`](../internal/order/workflow_test.go#L300) covers both outcomes of the slow change (success and conflict).

The browser does not decide expiry. It shows a countdown from `expiresAt` corrected by `serverTime` ([`polling.ts:40`](../web/src/polling.ts#L40)) and refetches once, 750 ms after the expected expiry ([`hooks.ts:22-27`](../web/src/hooks.ts#L22)).

### H. Worker crash and recovery

A workflow's state is not in the worker's memory in any durable sense. It is rebuilt by replaying the event history, so losing a worker loses no workflow state. The gateway's memory is the exception.

| When the worker stops | What happens |
|---|---|
| While orders are idle | Nothing is lost. Timers are kept by the server. Reads return 503 until a worker is back. A timer that fires meanwhile is acted on when a worker returns, so a hold can outlast its deadline by the length of the outage. |
| In the middle of a workflow task | The task times out on the server and is handed to a worker again. That worker replays the history; completed activities are read from history, not run again. |
| During a `ValidatePayment` attempt | The server sees no result within 10 s and schedules the next attempt. The lost attempt counts as one of the three. |
| For more than 45 s during validation | The server records the schedule-to-close timeout with no worker running. When a worker returns, the order fails with "could not be validated in time" and releases its seats. No charge is made. Verified manually. |
| After the gateway charged but before Temporal recorded the result | The activity is retried. A real provider would recognise the idempotency key. The simulated gateway keeps keys in the crashed process's memory, so the retry charges again. This is the known limit of the simulation. |
| During `book` or `release` | Retried with no attempt limit once a worker is back; the ledger answers duplicates from its records. |

Other restarts:

- **API:** stateless; nothing to recover. A request in flight gets a network error in the browser, which treats it as "outcome unknown" and reads the order.
- **Temporal dev server:** started with `--db-filename`, so histories and timers survive. Verified manually.
- **An Update sent while no worker is running** gets 504 after 15 s. In the end-to-end test it is applied when the worker returns ([`TestTimedOutPaymentIsSettledByReadingStatus`](../e2e/e2e_test.go#L340)). It could also be lost, for example if the server restarts before a worker accepts it. That is why 504 means "unknown" in both directions.

### I. Continue-as-new

A `FlightWorkflow` never completes, so its history would grow without bound, and Temporal limits a run to 2,000 Updates. After `FLIGHT_UPDATE_BUDGET` commands (default 500) the run hands its state to a fresh run:

```go
// internal/inventory/workflow.go:64-76
if err := workflow.Await(ctx, func() bool {
    return handled >= state.UpdateBudget || workflow.GetInfo(ctx).GetContinueAsNewSuggested()
}); err != nil {
    return err
}
if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
    return err
}
return workflow.NewContinueAsNewError(ctx, FlightWorkflow, FlightState{
    FlightID: state.FlightID, Ledger: ledger, UpdateBudget: state.UpdateBudget,
})
```

```mermaid
sequenceDiagram
    participant A as Inventory activity
    participant R1 as FlightWorkflow run 1
    participant R2 as FlightWorkflow run 2

    A->>R1: Update, order o7 seq 2
    R1->>R1: Ledger.Apply, record o7 seq 2 with its result
    Note over R1: budget reached, continue-as-new with the whole ledger
    R1--xA: the answer is lost in the switch
    A->>R2: retry, same command o7 seq 2
    R2->>R2: Ledger.Apply finds seq 2, returns the stored result
    R2-->>A: same answer as run 1 gave
```

- The whole ledger, including the per-order records, is the next run's input. That is why `Ledger`'s fields are exported and JSON-tagged.
- Temporal's own Update ID de-duplication ([`inventory/workflow.go:113`](../internal/inventory/workflow.go#L113)) works within one run only. The ledger records are what make a retry safe across the switch.
- The budget is checked after a workflow task's handlers have run, and one task can deliver several Updates, so a run may handle more than its budget. The end-to-end race therefore asserts "at least one hand-over", not an exact count ([`e2e_test.go:325-333`](../e2e/e2e_test.go#L325)).
- `FLIGHT_UPDATE_BUDGET` is workflow input, so it is read only when a flight workflow is first started.

---

## 4. Concurrency and distributed-system correctness

### How workflow code runs

A workflow's main function and its Update handlers are coroutines run by one dispatcher. Exactly one runs at a time, and control changes hands only where the running one blocks: `ExecuteActivity(...).Get`, a timer, `Await`, or `Mutex.Lock`. This is cooperative scheduling, not parallelism. It gives two rules:

1. **Code with no blocking call is atomic** with respect to the rest of that workflow.
2. **A blocking call is a point where other coroutines can run.** The code before it and the code after it are each still atomic. What is at risk is an invariant that spans the blocking point, such as "check the state, then write it". Only that critical section needs protection.

`FlightWorkflow` relies on rule 1: its handler has no blocking call at all. `OrderWorkflow` has handlers whose critical section contains an activity call, so it applies rule 2 with a mutex.

### The two mutexes

| | `workflow.Mutex` | `sync.Mutex` |
|---|---|---|
| Where | [`order.mu`](../internal/order/workflow.go#L61) | [`Gateway.mu`](../internal/payment/gateway.go#L23); `fakeInventory.mu` in tests |
| Protects | Order state across blocking points in workflow coroutines | Gateway maps and RNG against real goroutines |
| Kind | Deterministic and replay-safe; a waiting coroutine yields to the workflow dispatcher | A Go synchronization primitive: it makes goroutines wait, and the Go runtime schedules them |
| Wrong place for it | Activities (no workflow context there) | Workflow code: the SDK's dispatcher does not know about it, so a coroutine waiting on one would not yield to other coroutines. It is also not needed there. |

### Critical sections in `OrderWorkflow`

One rule, stated in the workflow's own comment ([`workflow.go:66-69`](../internal/order/workflow.go#L66)): **take the mutex, re-check the state, then act.**

| Section | Lines | Blocks inside? | Why the re-check matters |
|---|---|---|---|
| `setSeats` | [131-165](../internal/order/workflow.go#L131) | Yes, the inventory activity | While it waited for the mutex, a payment may have been accepted or the order expired |
| `submitPayment` | [170-180](../internal/order/workflow.go#L170) | No | A second payment queued behind the first must be refused |
| `expireIfDue` | [222-238](../internal/order/workflow.go#L222) | Yes, the release activity | A seat change in flight may have moved the deadline |

Validators run before an Update is accepted and reject early without writing anything to history. They are an optimisation. The check under the mutex is the one that decides, because the state can change between validation and getting the mutex. [`TestRequestsQueuedBehindSeatChange`](../internal/order/workflow_test.go#L369) queues a payment, a seat change and a second payment behind a slow seat change and asserts that exactly one payment is accepted. `workflow.Mutex` does not promise first-come-first-served, so the test does not assert which one.

`pay` runs outside the mutex. That is safe because it starts only after `PAYMENT_PROCESSING` was set under the mutex, and from then on every guard refuses seat changes, payments and expiry.

### Single writer

Each piece of state has one writer ([table in section 1](#who-owns-which-state)). The API never writes state; it sends requests to the owner. An order never writes seat state; it sends commands to the flight. This is what removes the need for locks between processes. It does not make the owners agree with each other at every moment.

With several workers it depends on what the Temporal service does, not on anything in this code: the service hands out at most one workflow task per run at a time, and a worker that answers late for a superseded task is refused. Two workers should therefore not be able to advance one flight's ledger at once. This was not tested here.

### Mechanisms and what breaks without them

| Mechanism | Protects against | If it were removed |
|---|---|---|
| Non-blocking flight Update handler | Two orders holding one seat | A blocking call placed between the seat check and the seat write would let a second command run in between, and double booking would become possible. A blocking call elsewhere in the handler would not break the ledger's atomicity, but it would add an interleaving point that then has to be reasoned about. |
| All-or-nothing `hold` | Partial reservations | An order could end up with some of the seats it asked for and no clear answer. |
| `workflow.Mutex` + re-check | Expiry, payment and seat change overlapping | An order could expire while a hold is in flight, or accept two payments. |
| Ledger `(OrderID, Seq)` records | Retried or duplicated commands, including across continue-as-new | A retried `hold` could answer differently from the original; a late duplicate could re-hold released seats. |
| `stale` outcome | A delayed attempt arriving after newer commands | A slow, abandoned attempt of command 2 landing after command 3 (`release`) would re-hold the seats. |
| `Closed` flag | A finished order holding seats again | Seats could be held by an order that will never release them. |
| Update ID `<order>-<seq>` | The same command applied twice within one run | Covered again by the ledger records; this layer only saves work. |
| Order `version` | A delayed browser request overwriting a newer one | A stale tab or a retried request could change seats and restart the timer. |
| Status change under the mutex | Double payment | Two `ChargePayment` schedules for one order. |
| Gateway idempotency key | A retried charge attempt | Every retry of a lost attempt would charge again, even inside one process. |
| Workflow ID `order-<id>` + reject duplicate | Two workflows for one order | Two independent state machines, two charges. |
| No attempt limit on inventory commands | The order giving up while it and the flight disagree | A give-up after N attempts would leave seats held with no owner, or an order without its seats. The retries last only as long as the order workflow runs. |
| 45 s schedule-to-close on validation | "Processing" that never ends | With no worker, validation would wait indefinitely. |
| Poller option in `NewWorker` | The stall under bursts | See [debugging.md](debugging.md). |

### What Temporal guarantees, and what it does not

- **It does**, according to its documentation: persist every workflow decision before acting on it; replay a workflow to the same state, provided the workflow code is deterministic; fire timers durably; retry activities according to their policy; run one workflow task per run at a time. This design relies on those behaviours. It does not test them.
- **It does not give exactly-once activities.** An activity attempt whose completion was not recorded may run again, possibly while the first is still running. Every activity here is therefore meant to be idempotent (`ApplyInventoryCommand`; `ChargePayment` by key, within the limit of the simulated gateway) or harmless to repeat (`ValidatePayment`, `SendConfirmation`).
- **It does not give a transaction across workflows.** An order and its flight are two histories. A seat is held in the ledger slightly before the order records it; an expired order reports no seats slightly before the flight frees them. Keeping both histories in one store does not change this, and nothing reconciles the two independently. The order closes each gap by retrying its command until the flight answers, which works only while the order workflow is running and a worker is available. A terminated order workflow leaves the gap open.
- **It does not make an external call and its record atomic.** The gateway can charge and the worker can die before the result is recorded. A durable idempotency key at the provider is what closes that window for a retry.

### Safety and liveness

- **Safety** (nothing bad happens): one holder per seat, one accepted payment per order, no seat change after payment. Each is enforced inside a single workflow, so by design none depends on timing or on how many workers are running. That is an argument from the code and from Temporal's documented behaviour, supported by tests with one worker; it was not tested with several. "At most one charge" is not on this list: it depends on the gateway (see below).
- **Liveness** (something good eventually happens): expiry is acted on, a payment finishes, the order and flight agree again. These need a running worker and a workflow that has not been terminated or failed, and none has a time bound. With no worker, timers still fire on the server but no code reacts, so a hold lasts longer than its deadline and a payment stays in `PAYMENT_PROCESSING`.

### Several workers

Not tested. From the code:

| Area | With several worker processes |
|---|---|
| Workflows | Expected to be correct: state is in Temporal and any worker can run any task. |
| `StartFlights` | Safe to run in each; *use existing* makes it idempotent. |
| Inventory activity | Can run in a different process from the flight workflow. It talks to the flight through Temporal, not through memory. |
| Simulated gateway | **Not correct as a de-duplication store.** Each process has its own key map. A charge retried on another worker charges again. |
| Poller fix | Applies to each worker separately. Not measured with more than one. |

---

## 5. Temporal specifics

- **Updates, not Signals.** An Update is a request with an answer: the caller learns "held" or "seat taken" in the same call, and a validator can refuse without writing to history. With Signals the answer would need a second signal back and a hand-written correlation protocol.
- **Queries for reads.** A Query runs the handler on a worker against replayed state, so reads need a running worker and return 503 without one. A Query also works on a finished workflow, which is how the page shows a confirmed order. It stops working once the namespace's retention period removes the history (24 hours on the dev server's default namespace).
- **An activity to reach another workflow.** Workflow code cannot send an Update to another workflow, so `ApplyInventoryCommand` does it with a client. The activity is registered with the worker's own client ([`app.go:43`](../internal/app/app.go#L43)).
- **Activities referenced by method value.** The workflow names an activity by a method on a nil pointer (`var a *Activities; a.ValidatePayment`, [`workflow.go:245-248`](../internal/order/workflow.go#L245)). The SDK only reads the method's name; nothing is called on the nil pointer. This keeps the call type-checked.
- **Determinism.** Workflow code uses `workflow.Now`, never `time.Now`; no goroutines, no random numbers, no I/O. The ledger iterates over maps, which Go does in random order, but the iteration order never decides an outcome and every returned seat list is sorted ([`ledger.go:143`](../internal/inventory/ledger.go#L143), [`182`](../internal/inventory/ledger.go#L182)). The confirmation code is derived from the order ID, not generated ([`workflow.go:332`](../internal/order/workflow.go#L332)).
- **Finishing cleanly.** Both workflows wait for `AllHandlersFinished` before they return or continue-as-new ([`order/workflow.go:121`](../internal/order/workflow.go#L121), [`inventory/workflow.go:69`](../internal/inventory/workflow.go#L69)), so an Update that was accepted gets its answer when the workflow exits normally. A workflow that is terminated or fails does not answer.
- **Timeouts.** Start-to-close bounds one attempt and is what detects a dead worker. Schedule-to-close bounds the whole activity, including time spent waiting for a worker; only `ValidatePayment` has one.
- **Limits.** Temporal documents 2,000 Updates per run and 10 in flight at once. Continue-as-new handles the first. The second was not measured here; an Update refused for that reason would be retried by the activity after its 1 s backoff.
- **Task queues and the stall.** A worker polls a normal queue and its own sticky queue. The default pollers could all sit on the sticky queue; [`app.go:39`](../internal/app/app.go#L39) gives each queue its own. Details in [debugging.md](debugging.md).

---

## 6. Errors and recovery

Errors cross three boundaries, and each has one translation point.

**Workflow → API.** Business errors are non-retryable `ApplicationError`s with a type string ([`types.go:37-42`](../internal/order/types.go#L37)). [`translate`](../internal/api/service.go#L146) turns them, and the SDK's transport errors, into the service's own types:

| Cause | Service error | HTTP | Meaning for the client |
|---|---|---|---|
| Workflow not found | `ErrNotFound` | 404 | No such order |
| `SeatConflict` (with the taken seats) | `*ConflictError` | 409 `seat_conflict` | Definite no; pick other seats |
| `InvalidState` | `*StateError` | 409 `invalid_state` | Definite no; the order moved on |
| `InvalidSeats`, `InvalidCode`, bad input | `*InputError` | 422 `invalid_input` | Definite no; fix the request |
| Update ran out of time | `ErrTimeout` | 504 `timeout` | **Unknown.** Read the order. |
| Temporal unreachable; a Query not answered within 5 s, as with no worker ([`service.go:130`](../internal/api/service.go#L130)) | `ErrUnavailable` | 503 `unavailable` | Try again |
| Anything else | (unchanged) | 500 `internal` | Logged on the server |

Two details worth knowing:

- The SDK reports an Update timeout with its own type, which does not unwrap to `context.DeadlineExceeded` ([`service.go:154-160`](../internal/api/service.go#L154)). An earlier version missed it and returned 500. `TestTranslate` now checks the mapping against the SDK's real error values.
- An Update cannot reach a finished workflow, so the server says "not found". [`update`](../internal/api/service.go#L117) then reads the status and answers "the order is already CONFIRMED" (409) instead of a misleading 404.

**API → browser.** [`outcomeUnknown`](../web/src/api.ts#L58) splits errors in two: a 4xx is a definite refusal and is shown; anything else may have been applied, so the page shows a neutral notice, polls every second ([`polling.ts:19`](../web/src/polling.ts#L19)) and clears the notice once the order's status or version changes ([`OrderView.tsx:43-45`](../web/src/OrderView.tsx#L43)).

**Inside the workflow.** Three kinds of activity failure are handled differently: inventory commands have no attempt limit; validation failure is a business outcome (`FAILED`, seats released); a confirmation that cannot be sent is logged and ignored. The one compensation is `release`. There is no reconciliation or refund step for a charge whose outcome is unknown ([section 11](#payment)).

Outcomes that "cannot happen" (`stale` or `closed` for a live order, a failed `book` after a charge) return a plain error and fail the workflow ([`workflow.go:161-165`](../internal/order/workflow.go#L161), [`272-275`](../internal/order/workflow.go#L272)). In that case, and if an operator cancels or terminates the workflow during payment, the order's last readable status stays `PAYMENT_PROCESSING` and the page keeps polling. This is not handled.

---

## 7. Design patterns: what is really there

A pattern is listed as implemented only where the code has its defining structure, not merely something with a similar name.

| Pattern | Status | Evidence and comment |
|---|---|---|
| **Entity workflow / actor** | Implemented | `FlightWorkflow` is one long-lived addressable entity per flight that processes messages one at a time and owns its state. The standard Temporal answer to "many writers, one resource". Trade-off: one flight's commands are serial. |
| **Single writer** | Implemented | See the ownership table. Removes cross-process locking. |
| **State machine** | Implemented | [`Status`](../internal/order/types.go#L12) plus guards (`checkSeatChange`, `checkPayment`) plus transitions at [`workflow.go:151`](../internal/order/workflow.go#L151), [`178`](../internal/order/workflow.go#L178), [`230`](../internal/order/workflow.go#L230), [`277`](../internal/order/workflow.go#L277), [`289`](../internal/order/workflow.go#L289). Written as plain conditionals. |
| **State pattern** (GoF: one type per state) | Absent | Six states and five transitions do not justify six types. Correctly not used. |
| **Saga (orchestrated)** | Partial | The order workflow orchestrates hold → validate → charge → book across two owners and compensates with `release`. It is not a full saga: there is no compensation for the charge. |
| **Idempotency** | Implemented | Five places: ledger records, Update IDs, gateway key, workflow ID policy, same-seats no-op. |
| **Optimistic locking** | Implemented | Order `version` checked on every seat change. No lock is held between the browser's read and write. |
| **Retry** | Implemented | Four activity retry policies; SDK client retries; TanStack Query retries for reads. |
| **Dependency injection** | Implemented, by hand | Constructors and struct fields: `NewHandler(svc, log)`, `TemporalService{Client}`, `Activities{Gateway}`, `NewWorker(c, queue, gateway)`. No container. |
| **Dependency inversion** | Partial | Only at [`api.Service`](../internal/api/service.go#L47): the handlers define the interface they need; `TemporalService` implements it in production and `fakeService` in tests. `order` depends on concrete `inventory` and `payment` types. |
| **Adapter** | Partial | `TemporalService` adapts the Temporal client and its errors to the `Service` interface. `ApplyInventoryCommand` adapts an activity call to a workflow Update. |
| **Facade** | Partial | `internal/app` hides client and worker construction behind three functions. A convenience, not a subsystem boundary. |
| **Command** | Partial | `inventory.Command` is a command *message*: data describing a request, dispatched by a `switch` in `Apply`. It is not the GoF Command pattern (no object with an `Execute` method, no undo). |
| **CQRS** | CQRS-like only | Writes are Updates and reads are Queries, through separate handlers. Both use the same state; there is no separate read model. |
| **Strategy** | Absent | See below. |
| **Factory** | Absent | `NewGateway`, `NewLedger`, `NewHandler` are ordinary constructors. Nothing selects an implementation at run time. |
| **Repository** | Absent | No persistence layer exists to hide. `catalog` is a static lookup. |
| **Composition** | Ordinary Go | Structs hold their collaborators; `orderResponse` embeds `order.Snapshot` ([`handlers.go:47`](../internal/api/handlers.go#L47)). Not a pattern worth naming. |
| **Separation of concerns** | Implemented | HTTP, Temporal access, orchestration, seat rules, payment simulation and wiring are separate packages with one-way dependencies. |

### Is the Strategy pattern used for inventory or payment?

No.

- **Payment.** `order.Activities.Gateway` is the concrete `*payment.Gateway` ([`activities.go:14`](../internal/order/activities.go#L14)). There is no interface and no second implementation. Tests use the real gateway with a fixed seed.
- **Inventory.** The order workflow refers to the activity by a method on the concrete `*inventory.Activities` ([`workflow.go:300-303`](../internal/order/workflow.go#L300)). There is no interface here either.

What does exist is a **seam**, and it comes from Temporal, not from the code's design: a workflow calls an activity *by name*. Whatever is registered under `ApplyInventoryCommand` with the same signature will be called. The order workflow tests use this to substitute a fake ([`workflow_test.go:81-89`](../internal/order/workflow_test.go#L81)). That is late binding, but it is not Strategy: nothing in the code declares an abstraction or chooses between implementations.

**Would adding Strategy help?** Not now. There is one payment gateway and one inventory. An interface with a single implementation would add a type to read and nothing to gain; the tests already substitute what they need. If a real provider arrives, the right moment to introduce a `PaymentGateway` interface with two methods is then, declared in the `order` package, which is the consumer.

---

## 8. Could PostgreSQL replace the inventory?

**Not implemented.** This is an assessment of what the change would cost.

**The orchestration in [`order/workflow.go`](../internal/order/workflow.go) would not change**, as long as the replacement keeps the activity's name and signature:

```go
ApplyInventoryCommand(ctx context.Context, flightID string, cmd inventory.Command) (inventory.Result, error)
```

`setSeats`, `expireIfDue`, `pay` and `fail` only see a `Command` going out and a `Result` coming back.

**What would change:**

| File | Change |
|---|---|
| `internal/inventory` (new file) | An activity with the same name that, in one transaction, loads the flight's ledger row `FOR UPDATE`, calls `Ledger.Apply`, and saves it. The `Ledger` type and its tests move over intact. |
| [`inventory/workflow.go`](../internal/inventory/workflow.go) | `FlightWorkflow`, `StartFlight` and the Update-sending activity are deleted; `SeatMap` reads from the database. |
| [`app.go:37-56`](../internal/app/app.go#L37) | Register the new activity with a database handle; drop the `FlightWorkflow` registration and `StartFlights`. |
| [`cmd/worker/main.go:39`](../cmd/worker/main.go#L39), [`cmd/api/main.go`](../cmd/api/main.go) | Open the database; remove the `StartFlights` call. |
| [`api/service.go:64`](../internal/api/service.go#L64) | `SeatMap` needs the database handle. |
| [`config.go`](../internal/config/config.go), `Makefile` | A connection string; migrations; a database to run. |
| [`e2e/e2e_test.go`](../e2e/e2e_test.go), [`inventory/workflow_test.go`](../internal/inventory/workflow_test.go) | Helpers that query the flight workflow; the continue-as-new tests go away. |

So the swap is moderate and contained, and the reason is the `Ledger`'s isolation and the activity boundary, not an abstraction layer.

**What PostgreSQL would not fix.** Moving inventory to PostgreSQL alone does not make a seat change atomic with the order workflow. The seat write commits in PostgreSQL; the order's knowledge of it is an event in Temporal's history. Those are two systems with no shared transaction. The activity can commit and the worker can die before the result is recorded, so the retry must still be recognised. The `(order, seq)` rule and "retry until answered" stay exactly as they are; they just move into a table.

**It would not remove the per-flight bottleneck either, in this form.** Locking one ledger row per flight `FOR UPDATE` serializes writes per flight exactly as the flight workflow does now. Seat-level concurrency needs a different schema and transaction design: one row per seat, a transaction that locks only the requested seats (in a fixed order, to avoid deadlocks) and still succeeds or fails as a whole, and the per-order command records in their own table. That is a redesign of how the `Ledger`'s rules are stored and enforced, not a move.

**What it would give:** reads without a running worker, queries across flights, no continue-as-new, and a place for an outbox table if events are published.

---

## 9. SOLID and clean code

| Principle | Assessment | Evidence |
|---|---|---|
| **Single responsibility** | Mostly held | `Ledger`: seat rules only. `Gateway`: payment simulation only. `handlers.go`: HTTP only. `service.go`: Temporal access and error translation. Weak spot: [`inventory/workflow.go`](../internal/inventory/workflow.go) holds a workflow, an activity and two client helpers in 139 lines. |
| **Open/closed** | Not a goal here | Adding an order status means editing guards, the snapshot, the TypeScript union and the label map. Fine for six statuses; the compiler catches the TypeScript side through `Record<Order['status'], string>` ([`OrderView.tsx:7`](../web/src/OrderView.tsx#L7)). |
| **Liskov** | Held where it applies | `fakeService` and `TemporalService` both satisfy `Service`; the handler tests rely on that. One caveat: the fake returns the service's error types directly, so only `service_test.go` and the e2e tests check that the real service produces them. |
| **Interface segregation** | Held | `Service` has five methods and the handlers use all five. `TemporalService` holds the full `client.Client` (dozens of methods) but uses three; narrowing it would need a hand-written interface for no present benefit. |
| **Dependency inversion** | Partial, by choice | One consumer-side interface, at the HTTP boundary. Elsewhere concrete types. |
| **DRY** | Two deliberate repeats, one accidental | Deliberate: input rules are checked in the API and again in the workflow, with the same messages (for example "the payment code must be 5 digits" in [`handlers.go:169`](../internal/api/handlers.go#L169) and [`workflow.go:214`](../internal/order/workflow.go#L214)). The check itself is shared (`order.ValidCode`, `order.MaxSeatsPerOrder`); the messages are not. Accidental: `main`/`run` scaffolding is duplicated in the two commands; TypeScript types mirror Go by hand. |
| **KISS** | Held | Standard library HTTP, no ORM, no DI container, no code generation, one task queue, polling instead of push. |
| **YAGNI** | Held, one nit | No inventory interface, no event bus, no leases. Nit: `Handler.now` ([`handlers.go:27-31`](../internal/api/handlers.go#L27)) is a test seam that no test uses. |
| **Cohesion and coupling** | Good | Packages are small and one-directional. `order` knows `inventory`'s command vocabulary, which is real coupling but the natural direction. |

**Is it idiomatic Go?** Yes, with small blemishes.

- Idiomatic: small packages named for what they hold; one interface, defined by its consumer; errors as values with `errors.Is`/`errors.As` and typed errors; `run() error`; `context` passed first; `slog`; table-driven tests; the standard `ServeMux`.
- Not Java-style: no `IService`/`ServiceImpl` pairs, no getters and setters, no factories, no annotation-driven wiring.
- Blemishes: the method [`order.inventory`](../internal/order/workflow.go#L297) has the same name as the imported `inventory` package, which reads oddly inside that method; `catalog` is package-level state reached directly by handlers, so handler tests cannot vary the flights; `TemporalService` has exported fields instead of a constructor, which is fine but inconsistent with `NewHandler`.

None of these justifies a change before submission.

---

## 10. Testing strategy and gaps

Tests are layered so that each rule is checked at the cheapest level that can check it.

| Level | File | Tests | What it checks |
|---|---|---|---|
| Seat rules | [`ledger_test.go`](../internal/inventory/ledger_test.go) | 8 | Hold, change, release, book; conflicts change nothing; duplicates, stale commands, closed orders. |
| Flight workflow | [`inventory/workflow_test.go`](../internal/inventory/workflow_test.go) | 2 | Continue-as-new carries the whole ledger; malformed commands are refused. |
| Order workflow | [`order/workflow_test.go`](../internal/order/workflow_test.go) | 15 | Every status transition, timer behaviour, and the interleavings in section 4. Temporal's test environment with time skipping: a 15-minute hold runs in milliseconds. |
| Gateway | [`gateway_test.go`](../internal/payment/gateway_test.go) | 4 | 50 concurrent charges with one key create one charge; the failure rate over 20,000 calls. |
| API | [`handlers_test.go`](../internal/api/handlers_test.go), [`service_test.go`](../internal/api/service_test.go) | 9 | Status codes, validation before Temporal, error translation against real SDK error values. |
| Frontend | [`polling.test.ts`](../web/src/polling.test.ts), [`api.test.ts`](../web/src/api.test.ts) | 13 | Poll intervals, countdown arithmetic, "outcome unknown", the version sent with a seat change. |
| End to end | [`e2e/e2e_test.go`](../e2e/e2e_test.go) | 6 | The real worker and API against a real dev server, including the 20-request race and real 10-second timeouts. |

**How the order workflow tests fake the inventory.** They register the real activity type and replace its behaviour with a real `Ledger` behind a lock ([`workflow_test.go:28-43`](../internal/order/workflow_test.go#L28), [`81-89`](../internal/order/workflow_test.go#L81)). The seat rules in those tests are therefore the production rules. `slowCommand` delays one chosen command on the workflow clock, which is how a seat change is kept "in flight" while a timer fires.

**Why the 10-second payment timeout is tested end to end.** The test environment does not enforce activity timeouts on the workflow clock, so a mocked slow attempt never times out there. [`TestPaymentAttemptTimeout`](../e2e/e2e_test.go#L390) uses three real hung attempts against a real server instead; that one test takes about 35 s.

**Two guards that must not be weakened.**

- [`TestSeatRace`](../e2e/e2e_test.go#L243) fails if any of the 20 requests gets 504 or 503 ([lines 279-281](../e2e/e2e_test.go#L279)), requires exactly 1 success and 19 conflicts, and then checks the ledger and every order. A return of the stall fails this test.
- The poller option at [`app.go:39`](../internal/app/app.go#L39) is used by the e2e tests through `app.NewWorker`, so the tests run with the fix that production runs with.

**Gaps.**

| Gap | Risk |
|---|---|
| No tests for `config.Load` | Low. A bad default or parse would show at start-up. |
| `TemporalService` methods are exercised only end to end | Low. `translate` has unit tests; the rest is thin. |
| No React component tests; only pure functions are tested | Medium for UI regressions. The pages were checked by hand and by screenshots. |
| Worker crash and server restart are manual | Medium. Scripted in the README demo table, not automated. |
| Several workers | Not tested at all. |
| Load beyond 20 simultaneous requests for one flight | Not tested. |
| The stall fix | Statistical evidence on the dev server (0 of 240 runs), not proof, and no multi-node cluster. |

---

## 11. Limitations and production evolution

Everything in this section is **not implemented**. The README has the full limitations table; this section gives the reasoning for the items that are easy to get wrong.

### Alternatives considered for inventory

| Alternative | Why not here |
|---|---|
| PostgreSQL with transactions or row locks | A sound choice where measured throughput, query needs, retention or operations justify it ([section 8](#8-could-postgresql-replace-the-inventory)). Here it adds a second store, a schema and migrations, and the order workflow would need the same idempotency rules anyway. |
| An in-memory map in the worker | Lost on restart while the order workflows carry on. Not correct. |
| Signals with reply signals | Needs a hand-written request/response protocol. Updates give a synchronous answer and validators. |

### Pruning the ledger's order records

The ledger keeps one small record per order for ever and passes them all to each new run, so Temporal's payload size limit eventually caps the orders per flight. The obvious fix, dropping closed orders' records on continue-as-new, is **unsafe by itself**. `Apply` treats a command for an unknown order as new:

```go
rec := l.Orders[cmd.OrderID]   // zero value if the record was dropped
```

A late `hold` from an order whose record was dropped would pass both checks and hold seats for an order that has finished and will never release them. Pruning needs one of:

- **Retention:** keep a closed record longer than any command for that order can still arrive. With unlimited activity retries that bound does not exist today, so the retry policy would need a finite schedule-to-close first.
- **Fencing:** keep something small that still refuses stale commands, such as a compact set of closed order IDs, or refuse commands from orders created before a watermark.

### Hold leases

Today only the order can release its holds. If an operator terminates an order workflow, its seats stay held for ever. A lease (each hold carries an expiry that the ledger enforces) fixes that, but a naive lease breaks a rule the current design is built to keep: **a paid order does not lose its seats**. A lease must therefore:

- not expire while the order is in `PAYMENT_PROCESSING`. The order has to renew or pin the hold when payment is accepted (an earlier design had exactly such a "lock for payment" command);
- cover the case where a charge outcome is unknown. The seats must stay pinned until the outcome has been reconciled with the provider and the charge is then confirmed or reversed, however long that takes;
- be longer than the order's own timer plus the worst-case delay, so the order, not the lease, normally decides expiry.

### Events and push updates

1. **Emit events from the workflow.** After each status change the order workflow would run a `PublishOrderEvent` activity, retried until it succeeds. Delivery is at-least-once.
2. **Sequence numbers.** Each event would carry the order ID and a dedicated per-order event number. The existing `version` is not suitable: it counts seat changes only, so payment, confirmation and expiry events would repeat it.
3. **What consumers may discard.** With that number, duplicates can always be dropped. An *older* event can be dropped only if every event is a full snapshot of the order, because then the newest one supersedes the rest. If events describe changes ("seat 3C added"), an out-of-order event cannot simply be discarded: the consumer must apply events in order, which means buffering until the gap is filled or re-reading the order's state.
4. **A broker is transport, not a second source of truth.** Kafka, NATS or RabbitMQ would carry events to consumers; the workflows would remain the only authority, and a consumer in doubt would re-read the order. A broker was not added because nothing in the assignment consumes events and it is more infrastructure to run, not because it would compete with Temporal as a store.
5. **Push to browsers** over SSE, fanned out across API replicas, with slow polling as the fallback.

**Outbox.** For events published from a workflow, Temporal's durable activity scheduling does the outbox's job: the decision to publish is recorded with the state change and retried until it succeeds. That covers only state that lives in a workflow. If inventory moved to PostgreSQL, a seat change and its event would need an outbox row in the same database transaction.

### Why polling, not push

The source of truth for an order is a Temporal Query, which cannot be subscribed to. A push endpoint would either poll Temporal on the server or need the event pipeline above. Polling is stateless and survives API restarts. The rate follows the status ([`polling.ts:18`](../web/src/polling.ts#L18)): 5 s while idle, 1 s while paying or while a request's outcome is unknown, stopped at a terminal status. Measured in the running app: 3 order requests in 15 s while seats were held, none after confirmation, and the expired status shown 0.7 s after the server-side expiry.

### Payment

- A real provider with durable idempotency keys is what makes a retried charge safe. The simulated gateway's keys live in one process.
- A charge whose outcome is unknown needs reconciliation before any decision. The workflow would first ask the provider what happened to that idempotency key (or wait for its notification). Only then can it choose: if the charge exists, book the seats, or void or refund it if they can no longer be booked; if it does not exist, retry or release the seats. Releasing seats or refunding on a guess can leave a paying customer without seats, or return money that was never taken. None of this exists today: if all five charge attempts fail, the order fails and releases its seats without knowing whether the provider charged.
- A worker crash during validation uses one of the three attempts. Counting only real declines would need a workflow-level loop instead of the activity retry policy. The same choice is why the page cannot show "attempt 2 of 3": workflow code cannot see a running activity's attempt number.

### Operations

- **Retention.** A finished order is readable until the namespace's retention period removes it (24 hours on the dev server). After that the API returns 404. A system of record for bookings would need to be fed before then.
- **Sensitive data.** The payment code is in the event history unencrypted. A Payload Codec with a codec server is the standard fix.
- **Access control.** The order ID is the only credential.
- **Observability.** No metrics or tracing. The first alert to add is workflow task schedule-to-start latency, which is the metric that shows the stall.
