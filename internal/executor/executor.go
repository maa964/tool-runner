// Package executor runs registered tools as OS sub-processes and returns
// structured results.
//
// Design:
//   - Each Run call is synchronous: it blocks until the process exits or the
//     timeout fires.
//   - Stdout and stderr are captured in memory buffers.  Very large outputs
//     could exhaust memory; a production deployment should pipe to disk instead.
//   - On Linux the child is placed in its own process group (see sandbox
//     package) so the entire tree is killed on timeout, not just the direct
//     child.
package executor

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/example/ai-tool-runner/internal/registry"
	"github.com/example/ai-tool-runner/internal/sandbox"
)

// Result is the complete record of one tool execution.
// It is safe to marshal directly to JSON.
type Result struct {
	ToolName  string        `json:"tool_name"`
	StartTime time.Time     `json:"start_time"`
	EndTime   time.Time     `json:"end_time"`
	Duration  time.Duration `json:"duration_ns"` // nanoseconds; callers convert as needed
	Stdout    string        `json:"stdout"`
	Stderr    string        `json:"stderr"`
	ExitCode  int           `json:"exit_code"`
	// Error carries executor-level problems (timeout, sandbox rejection, …).
	// It is empty on clean process exits regardless of exit code.
	Error string `json:"error,omitempty"`
}

// Executor runs tool definitions using the OS exec subsystem.
type Executor struct {
	sb *sandbox.Sandbox
}

// New creates an Executor backed by the given Sandbox.
func New(sb *sandbox.Sandbox) *Executor {
	return &Executor{sb: sb}
}

// Run executes tool and returns the result.  Run is safe for concurrent use.
func (e *Executor) Run(tool registry.ToolDef) Result {
	start := time.Now()

	// Sandbox validation happens before any OS resource is allocated.
	if err := e.sb.Validate(tool); err != nil {
		return Result{
			ToolName:  tool.Name,
			StartTime: start,
			EndTime:   time.Now(),
			Duration:  time.Since(start),
			ExitCode:  -1,
			Error:     fmt.Sprintf("sandbox: %v", err),
		}
	}

	timeout := time.Duration(tool.Timeout) * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Build the command.  We do NOT use exec.CommandContext because that only
	// kills the direct child; instead we manage the kill ourselves via
	// sandbox.KillTree so the whole process group is reaped.
	cmd := exec.Command(tool.Command, tool.Args...) //nolint:gosec // command validated by sandbox
	e.sb.Apply(cmd, tool)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// Start the process, then wait with a deadline watcher.
	if err := cmd.Start(); err != nil {
		return Result{
			ToolName:  tool.Name,
			StartTime: start,
			EndTime:   time.Now(),
			Duration:  time.Since(start),
			ExitCode:  -1,
			Error:     fmt.Sprintf("start: %v", err),
		}
	}

	// waitCh carries the result of cmd.Wait().
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var waitErr error
	timedOut := false

	select {
	case waitErr = <-waitCh:
		// Process exited naturally (success or non-zero).
	case <-ctx.Done():
		// Deadline exceeded — kill the entire process group.
		timedOut = true
		sandbox.KillTree(cmd)
		// Drain the wait channel so the goroutine exits cleanly.
		<-waitCh
	}

	end := time.Now()
	res := Result{
		ToolName:  tool.Name,
		StartTime: start,
		EndTime:   end,
		Duration:  end.Sub(start),
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
	}

	switch {
	case timedOut:
		// 124 is the conventional exit code for a timeout (used by GNU timeout(1)).
		res.ExitCode = 124
		res.Error = fmt.Sprintf("timeout after %s", timeout)

	case waitErr == nil:
		res.ExitCode = 0

	default:
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
			res.Error = waitErr.Error()
		}
	}

	return res
}
