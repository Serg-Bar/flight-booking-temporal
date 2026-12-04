//go:build repro

// Package repro is a minimal reproduction of the stall described in the README
// ("Stall under a burst of requests"). It contains no booking code: one entity
// workflow with a trivial Update handler, and 20 callers that update it at the
// same instant. It is not part of `make test` or `make e2e`.
//
//	go test -race -tags repro -v ./e2e/repro/
//
// Environment:
//
//	REPRO_MODE=activity  (default) each caller is a workflow whose Update handler
//	                     runs an activity that updates the entity, as an order
//	                     does to a flight. Stalls with the SDK's default pollers.
//	REPRO_MODE=direct    20 goroutines update the entity directly. Did not stall.
//	REPRO_POLLERS=default  use the SDK's default workflow task pollers instead of
//	                     the behaviour the application's worker uses.
//	REPRO_ITER=120       bursts per run.
//
// The stall is timing dependent. It showed up within a minute or two when six
// copies ran in parallel with the race detector on (see the README for numbers).
package repro

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const (
	queue   = "repro"
	callers = 20
)

// Entity counts Updates. No activities, no continue-as-new.
func Entity(ctx workflow.Context) error {
	n := 0
	err := workflow.SetUpdateHandler(ctx, "apply", func(workflow.Context, string) (int, error) {
		n++
		return n, nil
	})
	if err != nil {
		return err
	}
	return workflow.Await(ctx, func() bool { return false })
}

// Caller has an Update whose handler runs one activity that updates the entity.
func Caller(ctx workflow.Context, entityID string) error {
	done := false
	err := workflow.SetUpdateHandler(ctx, "go", func(ctx workflow.Context, id string) (int, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 10 * time.Second,
			RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, MaximumInterval: 10 * time.Second},
		})
		var n int
		err := workflow.ExecuteActivity(ctx, "CallEntity", entityID, id).Get(ctx, &n)
		done = true
		return n, err
	})
	if err != nil {
		return err
	}
	return workflow.Await(ctx, func() bool { return done })
}

func update(ctx context.Context, c client.Client, workflowID, name, updateID string) (int, error) {
	h, err := c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID: workflowID, UpdateName: name, UpdateID: updateID,
		Args: []any{updateID}, WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return 0, err
	}
	var n int
	return n, h.Get(ctx, &n)
}

// pollers records the SDK's temporal_num_pollers gauge for each poller type.
type pollers struct {
	mu   *sync.Mutex
	open map[string]float64
	kind string
}

func (p pollers) WithTags(tags map[string]string) client.MetricsHandler {
	if k, ok := tags["poller_type"]; ok {
		p.kind = k
	}
	return p
}
func (p pollers) Counter(string) client.MetricsCounter { return client.MetricsNopHandler.Counter("") }
func (p pollers) Timer(string) client.MetricsTimer     { return client.MetricsNopHandler.Timer("") }
func (p pollers) Gauge(name string) client.MetricsGauge {
	if name != "temporal_num_pollers" {
		return client.MetricsNopHandler.Gauge("")
	}
	return gauge(func(v float64) { p.mu.Lock(); p.open[p.kind] = v; p.mu.Unlock() })
}
func (p pollers) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprintf("workflow task pollers: normal queue=%.0f sticky queue=%.0f", p.open["workflow_task"], p.open["workflow_sticky_task"])
}

type gauge func(float64)

func (g gauge) Update(v float64) { g(v) }

func TestStall(t *testing.T) {
	path, err := exec.LookPath("temporal")
	if err != nil {
		t.Skip("the temporal CLI is required")
	}
	direct := os.Getenv("REPRO_MODE") == "direct"
	iterations := 120
	if n, err := strconv.Atoi(os.Getenv("REPRO_ITER")); err == nil {
		iterations = n
	}
	// The application's setting (internal/app). REPRO_POLLERS=default removes it.
	options := worker.Options{
		WorkflowTaskPollerBehavior: worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{}),
	}
	if os.Getenv("REPRO_POLLERS") == "default" {
		options = worker.Options{}
	}

	ctx := context.Background()
	open := pollers{mu: &sync.Mutex{}, open: map[string]float64{}}
	quiet := tlog.NewStructuredLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv, err := testsuite.StartDevServer(ctx, testsuite.DevServerOptions{
		ExistingPath: path, LogLevel: "error", Stdout: io.Discard, Stderr: io.Discard,
		ClientOptions: &client.Options{Logger: quiet, MetricsHandler: open},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop() }()
	c := srv.Client()

	w := worker.New(c, queue, options)
	w.RegisterWorkflow(Entity)
	w.RegisterWorkflow(Caller)
	w.RegisterActivityWithOptions(func(ctx context.Context, entityID, id string) (int, error) {
		return update(ctx, c, entityID, "apply", fmt.Sprintf("%s-%d", id, activity.GetInfo(ctx).Attempt))
	}, activity.RegisterOptions{Name: "CallEntity"})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()

	stalls := 0
	var slowest time.Duration
	for it := 1; it <= iterations; it++ {
		entityID := fmt.Sprintf("entity-%d", it)
		if _, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: entityID, TaskQueue: queue}, Entity); err != nil {
			t.Fatal(err)
		}
		targets := make([]string, callers) // what each caller updates
		for i := range targets {
			targets[i] = entityID
			if !direct {
				targets[i] = fmt.Sprintf("caller-%d-%d", it, i)
				if _, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: targets[i], TaskQueue: queue}, Caller, entityID); err != nil {
					t.Fatal(err)
				}
			}
		}
		time.Sleep(300 * time.Millisecond) // let the first workflow tasks finish

		// The burst: every caller at the same instant.
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, target := range targets {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				name := "go"
				if direct {
					name = "apply"
				}
				if _, err := update(ctx, c, target, name, fmt.Sprintf("u-%d-%d", it, i)); err != nil {
					t.Errorf("iteration %d: %v", it, err)
				}
			}()
		}
		began := time.Now()
		close(start)
		finished := make(chan struct{})
		go func() { wg.Wait(); close(finished) }()

		stalled := false
	wait:
		for {
			select {
			case <-finished:
				break wait
			case <-time.After(time.Second):
			}
			if time.Since(began) < 3*time.Second {
				continue
			}
			if !stalled {
				stalled = true
				stalls++
			}
			d, err := c.DescribeWorkflowExecution(ctx, entityID, "")
			task := "unknown"
			if err == nil && d.PendingWorkflowTask != nil {
				task = d.PendingWorkflowTask.State.String()
			} else if err == nil {
				task = "none"
			}
			t.Logf("iteration %d stalled for %2.0fs: entity's workflow task %s; %s", it, time.Since(began).Seconds(), task, open)
		}
		took := time.Since(began)
		slowest = max(slowest, took)
		if stalled {
			t.Logf("iteration %d: the burst took %s", it, took.Round(time.Millisecond))
		}
		_ = c.TerminateWorkflow(ctx, entityID, "", "done")
		if !direct {
			for _, id := range targets {
				_ = c.TerminateWorkflow(ctx, id, "", "done")
			}
		}
	}
	t.Logf("RESULT: %d bursts of %d concurrent Updates, %d stalled (over 3 s), slowest %s", iterations, callers, stalls, slowest.Round(time.Millisecond))
	if stalls > 0 {
		t.Errorf("%d of %d bursts stalled", stalls, iterations)
	}
}
