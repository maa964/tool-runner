// Package logger writes and reads structured execution records in JSONL format.
//
// Design:
//   - One record per line, valid JSON on every line → trivially parseable by
//     jq, grep, or any log pipeline.
//   - A sync.Mutex serialises writes so multiple concurrent requests cannot
//     interleave partial lines.
//   - Reads re-open the file from disk, which keeps the writer's fd append-only
//     and avoids seeks that could corrupt in-flight writes.
package logger

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/example/ai-tool-runner/internal/executor"
)

// Entry is the JSONL record stored for every tool execution.
type Entry struct {
	ToolName   string    `json:"tool_name"`
	Role       string    `json:"role"`
	StartTime  time.Time `json:"start_time"`
	EndTime    time.Time `json:"end_time"`
	DurationMs int64     `json:"duration_ms"`
	ExitCode   int       `json:"exit_code"`
	Stdout     string    `json:"stdout"`
	Stderr     string    `json:"stderr"`
	Error      string    `json:"error,omitempty"`
}

// Logger appends JSONL records to a file and can replay them on demand.
type Logger struct {
	mu   sync.Mutex
	path string
	file *os.File
}

// New opens (or creates) the JSONL file at path for append-only writing.
func New(path string) (*Logger, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, fmt.Errorf("logger: open %q: %w", path, err)
	}
	return &Logger{path: path, file: f}, nil
}

// Write appends a single JSONL record derived from result.
// It is safe to call from multiple goroutines.
func (l *Logger) Write(result executor.Result, role string) error {
	entry := Entry{
		ToolName:   result.ToolName,
		Role:       role,
		StartTime:  result.StartTime,
		EndTime:    result.EndTime,
		DurationMs: result.Duration.Milliseconds(),
		ExitCode:   result.ExitCode,
		Stdout:     result.Stdout,
		Stderr:     result.Stderr,
		Error:      result.Error,
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("logger: marshal entry: %w", err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// Write the JSON line followed by a newline character.
	if _, err := fmt.Fprintf(l.file, "%s\n", data); err != nil {
		return fmt.Errorf("logger: write entry: %w", err)
	}
	return nil
}

// ReadAll reads every JSONL record from the log file and returns them in
// chronological order.  Malformed lines are silently skipped so a single
// corrupt record does not prevent reading the rest of the log.
func (l *Logger) ReadAll() ([]Entry, error) {
	// Open a separate read handle — never seek the writer's fd.
	f, err := os.Open(l.path)
	if err != nil {
		if os.IsNotExist(err) {
			return []Entry{}, nil
		}
		return nil, fmt.Errorf("logger: open for read %q: %w", l.path, err)
	}
	defer f.Close()

	var entries []Entry
	scanner := bufio.NewScanner(f)
	// Increase the buffer for very large stdout/stderr captures.
	scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
			// Skip malformed lines; a real deployment would emit a warning metric.
			continue
		}
		entries = append(entries, e)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("logger: scan %q: %w", l.path, err)
	}
	return entries, nil
}

// Close flushes and closes the underlying file.
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file.Close()
}
