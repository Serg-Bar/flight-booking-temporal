# Code walkthrough

How the code is organised, how a request moves through it, and how it stays correct under concurrency and failure. The [README](../README.md) covers setup, the API, the design decisions and the limitations; this document gives the code behind them.

Line numbers refer to the commit this document was written against.

**Contents**

1. [Structure](#1-structure)
2. [Packages](#2-packages)
3. [Runtime flows](#3-runtime-flows)
4. [Concurrency and correctness](#4-concurrency-and-correctness)
5. [Temporal-specific decisions](#5-temporal-specific-decisions)
6. [Errors and recovery](#6-errors-and-recovery)
7. [Testing](#7-testing)

---

## 1. Structure

Three processes and a browser:

| Process | Entry point | Role |
|---|---|---|
| Temporal dev server | `make temporal` | Stores workflow histories (SQLite file), fires timers, dispatches tasks. Runs no application code. |
| Worker | [`cmd/worker/main.go`](../cmd/worker/main.go) | Runs all workflow and activity code. Holds the simulated payment gateway in memory. |
| API | [`cmd/api/main.go`](../cmd/api/main.go) | Stateless HTTP server. Translates REST calls into Temporal start, Update and Query calls. |
| Web app | [`web/src/main.tsx`](../web/src/main.tsx) | React app. Polls the API and shows a local countdown. |

Two kinds of workflow hold all durable state:

- **`OrderWorkflow`**, one per order, ID `order-<uuid>`. It runs the order from creation to a terminal status.
- **`FlightWorkflow`**, one per flight, ID `flight-<id>`. It never ends; it holds the flight's seat inventory.

### Why an entity workflow and not a database

The inventory has one hard requirement: two orders must never hold the same seat. A workflow per flight meets it with no extra infrastructure. Temporal runs one workflow task per run at a time and the flight's Update handler never blocks, so seat commands are applied one at a time ([section 4](#4-concurrency-and-correctness)). The state is durable in the store that already holds the orders, and the assignment names entity workflows as an option.

A separate database would add a second store, a schema and migrations, and would not remove the hard part: a database transaction and a workflow history cannot commit together, so the order would still need the same idempotent, retried command. The costs of the workflow are that a flight's commands are serial, reads need a running worker, and Temporal's payload size limit bounds the ledger.

### Who owns which state

Each piece of state has one writer. The API never writes state; it sends requests to the owner. An order never writes seat state; it sends commands to the flight.

| State | Owner (the only writer) | Where it is stored | How others read it |
|---|---|---|---|
| Order status, seats, `version`, hold deadline, failure reason, confirmation code | `OrderWorkflow` ([`order` struct](../internal/order/workflow.go#L51)) | That workflow's event history | Query `status` |
| Seat states of a flight; last command per order | `FlightWorkflow` ([`Ledger`](../internal/inventory/ledger.go#L72)) | That workflow's event history; passed as input on continue-as-new | Query `seats` |
| Payment code | `OrderWorkflow`, until validation returns ([`workflow.go:249`](../internal/order/workflow.go#L249)) | Event history (Update argument, activity input), unencrypted | Never returned |
| Charges and idempotency keys | Simulated [`Gateway`](../internal/payment/gateway.go#L18) | Memory of one worker process | Tests only |
| Flight catalogue | [`catalog`](../internal/catalog/catalog.go#L41) | Compiled into the binary | `catalog.All`, `catalog.Get` |
| Current order ID, selected seats, typed code | Browser | URL hash and React state | — |

### Package dependencies

Arrows mean "imports". The direction is one-way, with no cycles. `payment`, `catalog` and `config` import nothing from the project and nothing from Temporal.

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

### Wiring

Dependencies are passed by hand in the two `run` functions. One function builds the worker for both `cmd/worker` and the end-to-end tests, so the tests run the same registration and the same poller option as production:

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
- The poller option is the fix for the stall described in [debugging.md](debugging.md).
- `StartFlights` uses the conflict policy *use existing* ([`inventory/workflow.go:84`](../internal/inventory/workflow.go#L84)), so every worker start is safe to repeat.

---

## 2. Packages

| Package | Responsibility |
|---|---|
| `cmd/api`, `cmd/worker` | Entry points. [`cmd/api`](../cmd/api/main.go#L27) loads config, dials Temporal and serves HTTP with graceful shutdown. [`cmd/worker`](../cmd/worker/main.go#L26) starts the flight workflows, builds the gateway and runs the worker. |
| `internal/config` | [`Load`](../internal/config/config.go#L36) reads the environment variables with defaults and validates them. |
| `internal/catalog` | Three hard-coded flights and their seat IDs ([`catalog.go:41`](../internal/catalog/catalog.go#L41)). The API validates seat IDs against it; the worker seeds each flight's ledger from it. |
| `internal/inventory` | The seat rules ([`Ledger`](../internal/inventory/ledger.go#L72)), the per-flight workflow ([`FlightWorkflow`](../internal/inventory/workflow.go#L36)), and the activity through which an order reaches a flight ([`ApplyInventoryCommand`](../internal/inventory/workflow.go#L108)). |
| `internal/order` | [`OrderWorkflow`](../internal/order/workflow.go#L70), its Update handlers and guards, and the payment [`Activities`](../internal/order/activities.go#L13). |
| `internal/payment` | The simulated [`Gateway`](../internal/payment/gateway.go#L18): random latency, a failure rate, and charges de-duplicated by idempotency key. |
| `internal/api` | HTTP handlers ([`NewHandler`](../internal/api/handlers.go#L34)), the [`Service`](../internal/api/service.go#L47) interface they depend on, and its Temporal implementation ([`TemporalService`](../internal/api/service.go#L58)). |
| `internal/app` | Shared wiring: [`Dial`](../internal/app/app.go#L21), [`NewWorker`](../internal/app/app.go#L37), [`StartFlights`](../internal/app/app.go#L49). |
| `web/src` | The React app, grouped by feature. |

### `internal/inventory`

A [`Command`](../internal/inventory/ledger.go#L39) `{OrderID, Seq, Kind, Seats}` is a seat request from an order: `hold`, `release` or `book`. A [`Result`](../internal/inventory/ledger.go#L58) is `ok`, `conflict`, `invalid`, `closed` or `stale`; business outcomes are values, not errors. The `Ledger` is plain Go with no Temporal import, and [`Apply`](../internal/inventory/ledger.go#L93) is the only way to change it:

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

- **The result is stored, not just the number.** A retried `hold` must get the same answer as the original. If the first attempt answered "conflict" and the seat was freed before the retry arrived, re-running the command would answer "ok" and the two attempts would disagree (`TestDuplicateReturnsStoredResult`).
- **Closed orders.** After `release` or `book`, a later `hold` from the same order is refused ([`ledger.go:105`](../internal/inventory/ledger.go#L105)).
- **Plain Go.** The seat rules are tested without Temporal, and the same type serves as the fake inventory in the order workflow tests.

### `internal/order`

| Symbol | Purpose |
|---|---|
| [`OrderWorkflow`](../internal/order/workflow.go#L70) | Registers handlers, then runs the main loop: wait for the deadline or a payment. |
| [`order.setSeats`](../internal/order/workflow.go#L129) | Update handler: hold seats through the inventory. |
| [`order.submitPayment`](../internal/order/workflow.go#L169) | Update handler: accept the code and switch to `PAYMENT_PROCESSING`. |
| [`order.checkSeatChange`](../internal/order/workflow.go#L183), [`checkPayment`](../internal/order/workflow.go#L203) | Guards. Used twice each: as the Update validator and again under the mutex. |
| [`order.expireIfDue`](../internal/order/workflow.go#L221) | Expiry, under the mutex. |
| [`order.pay`](../internal/order/workflow.go#L244) | Validate, charge, book, confirm. |
| [`order.inventory`](../internal/order/workflow.go#L297) | Sends the next sequenced command to the flight. |

### `internal/payment`

`Validate` sleeps a random time up to `PAYMENT_LATENCY`, honours cancellation, and fails at the configured rate or for the always-fail code. `Charge` is a check-and-insert under a `sync.Mutex` ([`gateway.go:23`](../internal/payment/gateway.go#L23)): activities run on ordinary goroutines, and several can call the gateway at once.

### `internal/api`

Handlers validate input before calling Temporal: UUID order ID, known flight, known seats, 5-digit code, a 64 KiB body limit, unknown JSON fields refused. The workflow validates again, because the API is not the only possible client of a workflow. [`translate`](../internal/api/service.go#L146) and [`writeError`](../internal/api/handlers.go#L228) map errors ([section 6](#6-errors-and-recovery)).

### `web/src`

| File | Purpose |
|---|---|
| [`api.ts`](../web/src/api.ts) | Typed `fetch` wrapper, `ApiError`, and [`outcomeUnknown`](../web/src/api.ts#L58): any error that is not a 4xx may still have been applied. |
| [`App.tsx`](../web/src/App.tsx) | Flight list; keeps the current order in the URL hash so a reload returns to it. |
| [`booking/OrderView.tsx`](../web/src/booking/OrderView.tsx) | The order page: the order's queries, the two mutations (hold seats, pay), the seat selection and the notices. |
| [`booking/hooks.ts`](../web/src/booking/hooks.ts) | `useOrder`, `useSeats`, `useCountdown`. |
| [`booking/polling.ts`](../web/src/booking/polling.ts), [`booking/seats.ts`](../web/src/booking/seats.ts) | Pure functions: poll interval per status, countdown arithmetic with clock-skew correction, and how one seat is shown. Free of React, so they are unit tested. |
| [`booking/SeatMap.tsx`](../web/src/booking/SeatMap.tsx) | The cabin as an ARIA grid with arrow-key navigation, and the legend. |
| [`booking/OrderStatusPanel.tsx`](../web/src/booking/OrderStatusPanel.tsx), [`Countdown.tsx`](../web/src/booking/Countdown.tsx), [`PaymentForm.tsx`](../web/src/booking/PaymentForm.tsx) | Presentational parts of the order page. |
| [`components/`](../web/src/components) | What the flight list and the order page share: `Icon`, `Notice`, `Loading`. |

Server state lives in TanStack Query's cache; only UI state (selected seats, typed code, messages) is in `useState`.

---

## 3. Runtime flows

### Create an order

1. The browser calls `POST /api/orders {flightId}` ([`api.ts:85`](../web/src/api.ts#L85)).
2. [`createOrder`](../internal/api/handlers.go#L91) checks the flight exists (422 otherwise) and calls [`TemporalService.CreateOrder`](../internal/api/service.go#L71).
3. `CreateOrder` generates a UUID and starts `OrderWorkflow` with ID `order-<uuid>` and reuse policy *reject duplicate*. It returns a `PENDING` snapshot built locally; it does not wait for a worker.
4. The workflow sets `status = PENDING` and `deadline = now + HoldDuration` ([`workflow.go:71-76`](../internal/order/workflow.go#L71)). Before any seats, that deadline is an idle expiry.

### Reserve seats; two users want the same seat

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

It has no blocking call, so nothing else in that workflow can run between its first and last line. The first command marks the seats held; the second finds them held by another order and returns `conflict` without changing anything ([`ledger.go:138-147`](../internal/inventory/ledger.go#L138)).

**All or nothing.** `hold` checks every requested seat first and writes only if all are free or already the caller's. A conflict on one seat leaves the order's previous seats untouched (`TestSeatConflictKeepsPreviousSelection`).

**Failure paths.**

- No answer within 15 s ([`handlers.go:24`](../internal/api/handlers.go#L24)) → 504 `timeout`. The Update may still be applied later; the browser reads the order until it settles.
- The flight workflow is switching runs or the worker is busy → the activity fails with a transport error and is retried, with no attempt limit, for as long as the order workflow is running.
- Unknown seat → 422 from the API, before Temporal is involved.

### Change seats

The same path, with three additions in [`order.setSeats`](../internal/order/workflow.go#L129) and [`checkSeatChange`](../internal/order/workflow.go#L183):

- **Same seats again** → a no-op before any inventory call; the timer keeps running ([`workflow.go:139`](../internal/order/workflow.go#L139)).
- **Different seats** → `hold` frees the dropped seats and holds the new ones in one step ([`ledger.go:149-156`](../internal/inventory/ledger.go#L149)). On success the deadline moves to now + hold duration ([`workflow.go:152`](../internal/order/workflow.go#L152)).
- **Out-of-date request** → refused:

```go
// internal/order/workflow.go:197-199
if version != o.version && !slices.Equal(seats, o.seats) {
    return stateError("the seat selection has changed since this request was made; refresh and try again")
}
```

`version` counts applied seat changes, and the browser sends the version it last saw ([`OrderView.tsx:76`](../web/src/booking/OrderView.tsx#L76)). Without this check a delayed or duplicated request could undo a newer selection and restart the timer.

### Pay: success and failure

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

- **The timer stops** because the main loop only waits while the status is `PENDING` or `SEATS_HELD` ([`workflow.go:97`](../internal/order/workflow.go#L97)). The order does not expire its seats mid-payment.
- **A second payment or a seat change is refused** from this point: both guards reject `PAYMENT_PROCESSING`.
- **The code is cleared** from workflow state as soon as validation returns ([`workflow.go:249`](../internal/order/workflow.go#L249)). It remains in the event history.
- **Failure reasons** are distinct: three failed attempts ([`workflow.go:252`](../internal/order/workflow.go#L252)), the 45 s limit ([`workflow.go:254-257`](../internal/order/workflow.go#L254)), or a failed charge ([`workflow.go:265`](../internal/order/workflow.go#L265)). All three go through [`fail`](../internal/order/workflow.go#L288), which sends `release`.
- **After a successful charge** the only step left is `book`, which has no attempt limit. If the workflow is terminated in this window, the charge stands and the seats stay held, not booked.

### Expiry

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

The wait ends for one of three reasons: the deadline passed, a seat change moved the deadline (loop again with the new one), or a payment was accepted (leave the loop). On a timeout, [`expireIfDue`](../internal/order/workflow.go#L221) takes the mutex, checks again that the order is still unpaid and past its deadline, sets `EXPIRED`, clears the seats and sends `release`.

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

The browser does not decide expiry. It shows a countdown from `expiresAt` corrected by `serverTime` ([`polling.ts:52`](../web/src/booking/polling.ts#L52)) and refetches once, 750 ms after the expected expiry ([`hooks.ts:23-28`](../web/src/booking/hooks.ts#L23)). A failed or expired order reports its status slightly before the flight frees its seats, so the seat map is refreshed every second after the order ends for as long as it still shows this order holding a seat ([`polling.ts:42`](../web/src/booking/polling.ts#L42)). The condition is that no seat is this order's any more ([`seats.ts:60`](../web/src/booking/seats.ts#L60)), not that the seats are free, so it also ends when another order takes them at once.

### Continue-as-new

A `FlightWorkflow` never completes, and Temporal limits a run to 2,000 Updates. Once a run has handled `FLIGHT_UPDATE_BUDGET` commands, or earlier if Temporal suggests continue-as-new, it hands its state to a fresh run. The budget is a configurable threshold (default 500), not a hard limit:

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

- The whole ledger, including the per-order records, is the next run's input.
- Temporal's own Update ID de-duplication ([`inventory/workflow.go:113`](../internal/inventory/workflow.go#L113)) works within one run only. The ledger records are what make a retry safe across the switch.
- The budget is checked after a workflow task's handlers have run, and one task can deliver several Updates, so a run may handle more than its budget. The end-to-end race therefore asserts "at least one hand-over", not an exact count ([`e2e_test.go:325-333`](../e2e/e2e_test.go#L325)).

### Worker crash and recovery

Workflow state is rebuilt by replaying the event history, so losing a worker loses no workflow state. The gateway's memory is the exception.

| When the worker stops | What happens |
|---|---|
| While orders are idle | Nothing is lost. Timers are kept by the server. Reads return 503 until a worker is back. A timer that fires meanwhile is acted on when a worker returns, so a hold can outlast its deadline by the length of the outage. |
| In the middle of a workflow task | The task times out on the server and is handed to a worker again. That worker replays the history; completed activities are read from history, not run again. |
| During a `ValidatePayment` attempt | The server sees no result within 10 s and schedules the next attempt. The lost attempt counts as one of the three. |
| For more than 45 s during validation | The server records the schedule-to-close timeout. When a worker returns, the order fails with "could not be validated in time" and releases its seats. No charge is made. Verified manually. |
| After the gateway charged but before Temporal recorded the result | The activity is retried. A real provider would recognise the idempotency key. The simulated gateway keeps keys in the crashed process's memory, so the retry charges again. |
| During `book` or `release` | Retried with no attempt limit once a worker is back; the ledger answers duplicates from its records. |

Other restarts:

- **API:** stateless; nothing to recover. A request in flight gets a network error in the browser, which treats it as "outcome unknown" and reads the order.
- **Temporal dev server:** started with `--db-filename`, so histories and timers survive. Verified manually.
- **An Update sent while no worker is running** gets 504 after 15 s. In the end-to-end test it is applied when the worker returns ([`TestTimedOutPaymentIsSettledByReadingStatus`](../e2e/e2e_test.go#L340)). It could also be lost, for example if the server restarts before a worker accepts it. That is why 504 means "unknown" in both directions.

---

## 4. Concurrency and correctness

### How workflow code runs

A workflow's main function and its Update handlers are coroutines run by one dispatcher. Exactly one runs at a time, and control changes hands only where the running one blocks: `ExecuteActivity(...).Get`, a timer, `Await`, or `Mutex.Lock`. That gives two rules:

1. **Code with no blocking call is atomic** with respect to the rest of that workflow.
2. **A blocking call is a point where other coroutines can run.** An invariant that spans the blocking point, such as "check the state, then write it", needs protection.

`FlightWorkflow` relies on rule 1: its handler has no blocking call. `OrderWorkflow` has handlers whose critical section contains an activity call, so it applies rule 2 with a `workflow.Mutex` ([`order.mu`](../internal/order/workflow.go#L61)), which is deterministic and replay-safe.

### Critical sections in `OrderWorkflow`

One rule, stated in the workflow's own comment ([`workflow.go:66-69`](../internal/order/workflow.go#L66)): **take the mutex, re-check the state, then act.**

| Section | Lines | Blocks inside? | Why the re-check matters |
|---|---|---|---|
| `setSeats` | [131-165](../internal/order/workflow.go#L131) | Yes, the inventory activity | While it waited for the mutex, a payment may have been accepted or the order expired |
| `submitPayment` | [170-180](../internal/order/workflow.go#L170) | No | A second payment queued behind the first must be refused |
| `expireIfDue` | [222-238](../internal/order/workflow.go#L222) | Yes, the release activity | A seat change in flight may have moved the deadline |

Validators run before an Update is accepted and reject early without writing anything to history. The check under the mutex is the one that decides, because the state can change between validation and getting the mutex. [`TestRequestsQueuedBehindSeatChange`](../internal/order/workflow_test.go#L369) queues a payment, a seat change and a second payment behind a slow seat change and asserts that exactly one payment is accepted.

`pay` runs outside the mutex. That is safe because it starts only after `PAYMENT_PROCESSING` was set under the mutex, and from then on every guard refuses seat changes, payments and expiry.

### What protects against what

| Mechanism | Protects against |
|---|---|
| Non-blocking flight Update handler | Two orders holding one seat |
| All-or-nothing `hold` | Partial reservations |
| `workflow.Mutex` + re-check | Expiry, payment and seat change overlapping; a second accepted payment |
| Ledger `(OrderID, Seq)` records | Retried or duplicated commands answering differently, including across continue-as-new |
| `stale` outcome | A delayed attempt of an older command re-holding released seats |
| `Closed` flag | A finished order holding seats again |
| Update ID `<order>-<seq>` | The same command applied twice within one run; the ledger records cover it again |
| Order `version` | A delayed browser request overwriting a newer selection and restarting the timer |
| Gateway idempotency key | A retried charge attempt charging again, within one worker process |
| Workflow ID `order-<id>` + reject duplicate | Two workflows for one order |
| No attempt limit on inventory commands | The order giving up while it and the flight disagree |
| 45 s schedule-to-close on validation | A payment that stays "processing" with no worker |
| Poller option in `NewWorker` | The stall under bursts ([debugging.md](debugging.md)) |

### What Temporal does not guarantee

- **Exactly-once activities.** An attempt whose completion was not recorded may run again, so every activity here is idempotent (`ApplyInventoryCommand`; `ChargePayment` by key, within the limit of the simulated gateway) or harmless to repeat (`ValidatePayment`, `SendConfirmation`).
- **A transaction across workflows.** A seat is held in the ledger slightly before the order records it, and an expired order reports no seats slightly before the flight frees them. The order closes each gap by retrying its command until the flight answers, which needs a running worker and an order workflow that has not been terminated.
- **An atomic external call and record.** The gateway can charge and the worker can die before the result is recorded. Only a durable idempotency key at the provider closes that window, so "at most one charge" depends on the gateway.

The safety rules (one holder per seat, one accepted payment per order, no seat change after payment) are each enforced inside a single workflow. Expiry, payment completion and the order and flight agreeing again need a running worker and have no time bound.

### Several workers

Not tested. From the code: workflow state is in Temporal and any worker can run any task; `StartFlights` is safe to run in each worker; the inventory activity reaches the flight through Temporal, not through memory. The simulated gateway is **not correct as a de-duplication store** across workers: each process has its own key map, so a charge retried on another worker charges again. The poller fix was not measured with more than one worker.

---

## 5. Temporal-specific decisions

- **Updates, not Signals.** An Update is a request with an answer: the caller learns "held" or "seat taken" in the same call, and a validator can refuse without writing to history. With Signals the answer would need a second signal back and a correlation protocol.
- **Queries for reads.** A Query runs the handler on a worker against replayed state, so reads need a running worker and return 503 without one. A Query also works on a finished workflow, which is how the page shows a confirmed order, until the namespace's retention period removes the history (24 hours on the dev server's default namespace).
- **An activity to reach another workflow.** Workflow code cannot send an Update to another workflow, so `ApplyInventoryCommand` does it with the worker's own client ([`app.go:43`](../internal/app/app.go#L43)).
- **Determinism.** Workflow code uses `workflow.Now`, never `time.Now`; no goroutines, no random numbers, no I/O. The ledger iterates over maps, but the iteration order never decides an outcome and every returned seat list is sorted ([`ledger.go:143`](../internal/inventory/ledger.go#L143), [`182`](../internal/inventory/ledger.go#L182)). The confirmation code is derived from the order ID, not generated ([`workflow.go:332`](../internal/order/workflow.go#L332)).
- **Finishing cleanly.** Both workflows wait for `AllHandlersFinished` before they return or continue-as-new ([`order/workflow.go:121`](../internal/order/workflow.go#L121), [`inventory/workflow.go:69`](../internal/inventory/workflow.go#L69)), so an accepted Update gets its answer when the workflow exits normally.
- **Limits.** Temporal documents 2,000 Updates per run and 10 in flight at once. Continue-as-new handles the first. The second was not measured here; an Update refused for that reason would be retried by the activity after its 1 s backoff.
- **Task queues and the stall.** A worker polls a normal queue and its own sticky queue. The default pollers could all sit on the sticky queue; [`app.go:39`](../internal/app/app.go#L39) gives each queue its own. Details in [debugging.md](debugging.md).

**Activity timeouts and retries.** Start-to-close bounds one attempt and detects a dead worker. Schedule-to-close bounds the whole activity, including time spent waiting for a worker. The four option sets at the top of [`workflow.go`](../internal/order/workflow.go#L19) encode four different decisions:

| Activity | Timeouts | Attempts | Why |
|---|---|---|---|
| `ApplyInventoryCommand` | 10 s per attempt | Unlimited, backoff 1 s → 10 s | Safe to repeat. Giving up would leave the order and the flight disagreeing. |
| `ValidatePayment` | 10 s per attempt, 45 s overall | 3 | The assignment's rule. The overall limit also bounds waiting for a worker. |
| `ChargePayment` | 10 s per attempt | 5 | Idempotent by key. Bounded, so a broken gateway fails the order instead of hanging it. |
| `SendConfirmation` | 10 s per attempt | 3 | Best effort. The booking stands whether or not it is sent. |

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

- The SDK reports an Update timeout with its own type, which does not unwrap to `context.DeadlineExceeded`, so `translate` maps it explicitly ([`service.go:154-160`](../internal/api/service.go#L154)). `TestTranslate` checks the mapping against the SDK's real error values.
- An Update cannot reach a finished workflow, so the server says "not found". [`update`](../internal/api/service.go#L117) then reads the status and answers "the order is already CONFIRMED" (409) instead of a misleading 404.

**API → browser.** [`outcomeUnknown`](../web/src/api.ts#L58) splits errors in two: a 4xx is a definite refusal and is shown; anything else may have been applied, so the page shows a neutral notice, polls every second ([`polling.ts:19`](../web/src/booking/polling.ts#L19)) and clears the notice once the order's status or version changes ([`OrderView.tsx:44-47`](../web/src/booking/OrderView.tsx#L44)).

**Inside the workflow.** Inventory commands have no attempt limit; a validation failure is a business outcome (`FAILED`, seats released); a confirmation that cannot be sent is logged and ignored. The one compensation is `release`. There is no reconciliation or refund step for a charge whose outcome is unknown.

**Not handled.** Outcomes that should not occur (`stale` or `closed` for a live order, a failed `book` after a charge) return a plain error and fail the workflow ([`workflow.go:161-165`](../internal/order/workflow.go#L161), [`272-275`](../internal/order/workflow.go#L272)). In that case, and if an operator cancels or terminates the workflow during payment, the order's last readable status stays `PAYMENT_PROCESSING` and the page keeps polling.

---

## 7. Testing

Each rule is checked at the cheapest level that can check it.

| Level | File | Tests | What it checks |
|---|---|---|---|
| Seat rules | [`ledger_test.go`](../internal/inventory/ledger_test.go) | 8 | Hold, change, release, book; conflicts change nothing; duplicates, stale commands, closed orders. |
| Flight workflow | [`inventory/workflow_test.go`](../internal/inventory/workflow_test.go) | 2 | Continue-as-new carries the whole ledger; malformed commands are refused. |
| Order workflow | [`order/workflow_test.go`](../internal/order/workflow_test.go) | 15 | Every status transition, timer behaviour, and the interleavings in section 4. Temporal's test environment with time skipping: a 15-minute hold runs in milliseconds. |
| Gateway | [`gateway_test.go`](../internal/payment/gateway_test.go) | 4 | 50 concurrent charges with one key create one charge; the failure rate over 20,000 calls. |
| API | [`handlers_test.go`](../internal/api/handlers_test.go), [`service_test.go`](../internal/api/service_test.go) | 9 | Status codes, validation before Temporal, error translation against real SDK error values. |
| Frontend | [`polling.test.ts`](../web/src/booking/polling.test.ts), [`seats.test.ts`](../web/src/booking/seats.test.ts), [`api.test.ts`](../web/src/api.test.ts) | 24 | Poll intervals (including the seat map after the order ends), countdown arithmetic, "outcome unknown", the version sent with a seat change, how each seat is shown and labelled. |
| End to end | [`e2e/e2e_test.go`](../e2e/e2e_test.go) | 6 | The real worker and API against a real dev server, including the 20-request race and real 10-second timeouts. |

**The order workflow tests use the production seat rules.** They register the real activity type and replace its behaviour with a real `Ledger` behind a lock ([`workflow_test.go:28-43`](../internal/order/workflow_test.go#L28), [`81-89`](../internal/order/workflow_test.go#L81)). `slowCommand` delays one chosen command on the workflow clock, which is how a seat change is kept "in flight" while a timer fires.

**The 10-second payment timeout is tested end to end.** The test environment does not enforce activity timeouts on the workflow clock, so a mocked slow attempt never times out there. [`TestPaymentAttemptTimeout`](../e2e/e2e_test.go#L390) uses three real hung attempts against a real server; that one test takes about 35 s.

**The seat race guards the stall fix.** [`TestSeatRace`](../e2e/e2e_test.go#L243) fails if any of the 20 requests gets 504 or 503 ([lines 279-281](../e2e/e2e_test.go#L279)), requires exactly 1 success and 19 conflicts, and then checks the ledger and every order. It runs with the poller option at [`app.go:39`](../internal/app/app.go#L39) through `app.NewWorker`, as production does.

**Gaps.**

| Gap | Note |
|---|---|
| Several workers | Not tested. |
| Load beyond 20 simultaneous requests for one flight | Not tested. |
| Worker crash and server restart | Manual only; the steps are in the README's testing section. |
| React components | Only the pure functions are tested. The pages were checked by hand and by screenshots. |
| The stall fix | Statistical evidence on the dev server (0 of 240 runs), not proof, and no multi-node cluster. |
