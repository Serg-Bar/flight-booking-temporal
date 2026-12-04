# Debugging note: stall under a burst of requests

The end-to-end seat race exposed an intermittent stall. It was traced to the Go SDK worker's default workflow-task polling and fixed with one worker option. This note records the evidence, the fix, the measurements and what is still open. The README has the summary.

**Environment.** Temporal dev server only: Temporal CLI 1.10.1 (server 1.32.2), Go SDK 1.52.0, macOS. No multi-node cluster was tested.

## Symptom

With 20 requests for the same seats sent at the same instant (`TestSeatRace`), a flight workflow sometimes made no progress for 7 s to more than 90 s.

- Seat requests for that flight ended at the API's 15 s limit with 504, and seat-map reads for it timed out.
- The workflow then resumed by itself and finished every pending command within milliseconds.
- No run produced two holders of a seat or a double charge.

## Observations

1. **The waiting task was on the normal task queue.** A worker polls two queues for workflow tasks: its *sticky* queue, for workflows it has cached, and the *normal* queue, for everything else. The stalled flight's history shows its workflow task scheduled on the normal queue and timing out schedule-to-start.
2. **Nothing was polling the normal queue.** During stalls the SDK's own `temporal_num_pollers` gauge showed 0 pollers on the normal queue and 2 on the sticky queue in 653 of 666 one-second samples. The other 13 samples were the moments a stall ended.
3. **Poll-by-poll log of one stall** (gRPC interceptor on the worker's client):
   - 53 s without a single poll of the normal queue.
   - Sticky polls kept returning tasks, with backlog counts of 11, 7, 2 and 6.
   - A sticky long poll finally returned empty after 52.95 s. The next poll went to the normal queue and received the waiting task within 2 s.
4. **What precedes a stall.** The server aborts and re-admits the concurrent Updates ("workflow update was aborted"; the SDK client retries them), and the worker's completion of a workflow task is rejected with "Workflow task not found". The flight's next task is then scheduled on the normal queue.
5. **It does not need the booking code.** See the minimal reproduction below.

## Cause

By default a Go SDK worker runs two workflow-task pollers that share the normal and sticky queues. They choose the sticky queue while its last response reported a backlog (`getNextPollRequest` in the SDK's `internal/internal_task_pollers.go`). A comment in that file names the hazard: "a stale hint can move every poll to sticky".

That matches every observation: both pollers stayed on the sticky queue while the flight's task waited on the normal one.

## Minimal reproduction

[`e2e/repro/stall_test.go`](../e2e/repro/stall_test.go) contains no booking code: one entity workflow with a trivial Update handler and 20 callers at the same instant. No ledger, no continue-as-new. It is behind the build tag `repro` and is not run by `make`.

```bash
go test -race -tags repro -v ./e2e/repro/
```

| Variable | Effect |
|---|---|
| `REPRO_POLLERS=default` | Use the SDK's default pollers instead of the application's setting |
| `REPRO_MODE=activity` (default) | Each caller is a workflow whose Update handler runs an activity that updates the entity, as an order does to a flight |
| `REPRO_MODE=direct` | 20 goroutines update the entity directly |
| `REPRO_ITER=120` | Bursts per run |

A burst that takes more than 3 s counts as a stall. While it lasts, the test logs the entity's pending workflow task and the poller counts every second.

The stall is timing dependent and far more frequent on a busy machine. The loaded runs below used the race detector with six test processes in parallel.

| Reproduction variant | Bursts that stalled |
|---|---|
| `activity` mode, default pollers, loaded | 18 of 1,440 (8.5 s to 103 s) |
| `activity` mode, default pollers, unloaded, no race detector | 2 of 1,050 |
| `direct` mode, default pollers | 0 of 300, and no aborted Update at all |
| `activity` mode, eight shared pollers (`MaxConcurrentWorkflowTaskPollers: 8`), loaded | 0 of 720 |
| `activity` mode, separate pollers (the fix), loaded | 0 of 1,440 (slowest burst 0.9 s) |

The `direct` result shows that concurrent Updates to one workflow are not enough. The other workflows' tasks on the same worker are part of the trigger.

## Fix

One worker option in [`internal/app/app.go`](../internal/app/app.go):

```go
worker.Options{
	WorkflowTaskPollerBehavior: worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{}),
}
```

With this behaviour the SDK runs separate pollers for the normal and the sticky queue, so the normal queue always has one. No workflow, activity, API or timeout changed.

Eight shared pollers also showed no stall, but by the SDK's code they can still all move to the sticky queue. That option makes the stall less likely without removing its mechanism, so it was not chosen.

## Result in the application

`TestSeatRace` under the same load (race detector, six processes in parallel):

| | Default pollers | With the fix |
|---|---|---|
| Runs that stalled | 4 of 48 (2 of them failed the test) | 0 of 240 |
| Slowest seat request | over 15 s (API limit) | 1.6 s |

Unloaded, the full end-to-end suite passed 16 of 16 runs after the fix. `TestSeatRace` fails if any request gets no answer, so a return of the stall would be visible.

These are counts from repeated runs. They are strong evidence that the fix works, not proof that a stall cannot happen.

## Not established

- **The server-side trigger.** Why the server aborts and re-admits the concurrent Updates, and why the sticky queue keeps reporting a backlog. Both still happen with the fix: "workflow update was aborted" appeared in 149 of the 240 runs. They now cost a slower request, not a stall.
- **The "premature end of stream" warning.** The worker logged "Failed to process workflow task … premature end of stream" in 116 of the 240 runs. It comes from a consistency check in the SDK (`verifyAllEventsProcessed`), is not tied to continue-as-new, and leaves no failed or timed-out workflow task in the history. It accompanies the aborted Updates; its exact cause was not determined.
- **Other deployments.** Whether a multi-node Temporal cluster behaves the same. The polling logic is in the SDK and does not depend on the server; the trigger does.
- **Task slots and concurrency limits** were not measured directly. The worker kept polling throughout and ran the task as soon as it polled the right queue, so they are unlikely to be involved.
- **Version compatibility.** No sign of an SDK/server incompatibility was found, and none was ruled out.

## Recommended next steps

1. Run the reproduction against a real cluster.
2. Report the default-poller starvation upstream, with the reproduction.
3. Alert on workflow task schedule-to-start latency. That is the metric that shows this problem.
