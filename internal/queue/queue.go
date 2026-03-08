// Package queue provides a bounded FIFO task queue that serialises tool
// execution requests through a single worker goroutine.
//
// Design:
//   - A buffered channel acts as the queue; its capacity is configurable at
//     start time and bounds memory usage under load.
//   - A single worker goroutine processes jobs sequentially, which prevents
//     runaway parallelism and makes output deterministic.
//   - Each Job carries its own result channel so the HTTP handler can block
//     until completion or return early on context cancellation.
//   - Submit respects the caller's context, allowing the API layer to surface
//     a 503 when the queue is full instead of blocking indefinitely.
package queue

import (
	"context"
	"fmt"
	"sync"

	"github.com/example/ai-tool-runner/internal/executor"
	"github.com/example/ai-tool-runner/internal/registry"
)

// Job is a single unit of work placed on the queue.
type Job struct {
	// Tool is the fully resolved ToolDef to execute.
	Tool registry.ToolDef

	// Role is the caller's role, carried through to logging.
	Role string

	// Result receives exactly one executor.Result once the job completes.
	// The channel is buffered (capacity 1) so the worker never blocks on send.
	Result chan executor.Result
}

// NewJob creates a Job with a pre-allocated result channel.
func NewJob(tool registry.ToolDef, role string) Job {
	return Job{
		Tool:   tool,
		Role:   role,
		Result: make(chan executor.Result, 1),
	}
}

// Queue serialises tool executions through one internal worker.
type Queue struct {
	ch   chan Job
	exec *executor.Executor
	wg   sync.WaitGroup
}

// New creates a Queue with the given buffer capacity and executor.
// bufSize controls how many pending jobs can be queued before Submit blocks.
func New(exec *executor.Executor, bufSize int) *Queue {
	if bufSize <= 0 {
		bufSize = 64
	}
	return &Queue{
		ch:   make(chan Job, bufSize),
		exec: exec,
	}
}

// Start launches the background worker.  The worker runs until ctx is
// cancelled.  Call Stop() after the context is done to drain in-flight jobs.
func (q *Queue) Start(ctx context.Context) {
	q.wg.Add(1)
	go q.worker(ctx)
}

// worker processes jobs sequentially until ctx is cancelled or the channel
// is closed by Stop().
func (q *Queue) worker(ctx context.Context) {
	defer q.wg.Done()
	for {
		select {
		case <-ctx.Done():
			// Drain remaining jobs with a cancellation result so callers
			// don't block forever on their result channel.
			q.drain()
			return
		case job, ok := <-q.ch:
			if !ok {
				return
			}
			result := q.exec.Run(job.Tool)
			job.Result <- result
		}
	}
}

// drain sends a cancellation result for every job still in the channel buffer.
func (q *Queue) drain() {
	for {
		select {
		case job, ok := <-q.ch:
			if !ok {
				return
			}
			job.Result <- executor.Result{
				ToolName: job.Tool.Name,
				ExitCode: -1,
				Error:    "server shutting down",
			}
		default:
			return
		}
	}
}

// Submit enqueues a job.  It blocks until:
//   - the job is accepted by the queue (returns nil), or
//   - ctx is cancelled (returns ctx.Err()), or
//   - the queue channel is closed (returns an error).
func (q *Queue) Submit(ctx context.Context, job Job) error {
	select {
	case q.ch <- job:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("queue: submit cancelled: %w", ctx.Err())
	}
}

// Stop closes the job channel and waits for the worker to finish draining.
// Call Stop only after the context passed to Start has been cancelled.
func (q *Queue) Stop() {
	close(q.ch)
	q.wg.Wait()
}

// Depth returns the number of jobs currently waiting in the queue.
func (q *Queue) Depth() int {
	return len(q.ch)
}

// Cap returns the maximum number of jobs the queue can buffer.
func (q *Queue) Cap() int {
	return cap(q.ch)
}
