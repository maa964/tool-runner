// Package api wires the REST endpoints to the tool runner subsystems.
//
// Authentication:
//
//	Every request must carry an X-Agent-Role header whose value matches one of
//	the roles defined in the tool's allowed_roles list.  There are no
//	passwords or tokens — this model is intentional for an internal service
//	where callers are AI agents running in a trusted network.  A production
//	deployment should sit behind mTLS or an API gateway.
//
// Endpoints:
//
//	POST /run   — execute or enqueue a tool
//	GET  /tools — list all registered tools
//	GET  /logs  — return all execution log entries
//	GET  /health — liveness probe (no auth required)
package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/example/ai-tool-runner/internal/executor"
	"github.com/example/ai-tool-runner/internal/logger"
	"github.com/example/ai-tool-runner/internal/queue"
	"github.com/example/ai-tool-runner/internal/registry"
)

// -------- request / response types --------

// RunRequest is the JSON body for POST /run.
type RunRequest struct {
	// Tool is the registered tool name to execute.
	Tool string `json:"tool"`

	// Queued, when true, routes the request through the sequential task queue
	// instead of running it immediately in the handler goroutine.  This
	// prevents parallel execution of tools that must not overlap.
	Queued bool `json:"queued,omitempty"`
}

// RunResponse is the JSON body returned by POST /run.
type RunResponse struct {
	Status   string `json:"status"`             // "ok" | "error"
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
	// DurationMs is the wall-clock time of the tool execution in milliseconds.
	DurationMs int64 `json:"duration_ms"`
}

// errorResponse is the standard JSON error envelope.
type errorResponse struct {
	Error string `json:"error"`
}

// -------- Server --------

// Server is an http.Handler that implements the tool-runner REST API.
type Server struct {
	registry *registry.Registry
	exec     *executor.Executor
	queue    *queue.Queue
	log      *logger.Logger
	slog     *slog.Logger
	mux      *http.ServeMux
}

// New wires up all routes and returns a ready Server.
func New(
	reg *registry.Registry,
	exec *executor.Executor,
	q *queue.Queue,
	log *logger.Logger,
	sl *slog.Logger,
) *Server {
	s := &Server{
		registry: reg,
		exec:     exec,
		queue:    q,
		log:      log,
		slog:     sl,
		mux:      http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	// Go 1.22+ method-based routing patterns.
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /tools", s.handleListTools)
	s.mux.HandleFunc("GET /logs", s.handleListLogs)
	s.mux.HandleFunc("POST /run", s.handleRun)
}

// ServeHTTP satisfies http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Wrap with a thin request-logging middleware.
	wrapped := &responseRecorder{ResponseWriter: w, code: http.StatusOK}
	start := time.Now()
	s.mux.ServeHTTP(wrapped, r)
	s.slog.Info("request",
		"method", r.Method,
		"path", r.URL.Path,
		"status", wrapped.code,
		"duration_ms", time.Since(start).Milliseconds(),
		"remote", r.RemoteAddr,
	)
}

// -------- handlers --------

// handleHealth is a simple liveness probe — no auth needed.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"queue_depth": s.queue.Depth(),
		"queue_cap":   s.queue.Cap(),
		"tools":       s.registry.Len(),
	})
}

// handleListTools returns all registered tool definitions.
// Requires a valid X-Agent-Role header (any role).
func (s *Server) handleListTools(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireRole(w, r); !ok {
		return
	}
	tools := s.registry.List()
	writeJSON(w, http.StatusOK, map[string]any{"tools": tools})
}

// handleListLogs streams the entire JSONL log as a JSON array.
// Requires a valid X-Agent-Role header (any role).
func (s *Server) handleListLogs(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireRole(w, r); !ok {
		return
	}
	entries, err := s.log.ReadAll()
	if err != nil {
		s.slog.Error("read logs", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read log file")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": entries})
}

// handleRun executes or enqueues a registered tool.
//
// Flow:
//  1. Extract and validate X-Agent-Role.
//  2. Decode + validate the JSON request body.
//  3. Look up the tool in the registry.
//  4. Check the role has permission to run this tool.
//  5. Execute (directly or via queue).
//  6. Log the result.
//  7. Return structured JSON response.
func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	role, ok := requireRole(w, r)
	if !ok {
		return
	}

	var req RunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if req.Tool == "" {
		writeError(w, http.StatusBadRequest, `"tool" field is required`)
		return
	}

	tool, err := s.registry.Get(req.Tool)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	if !s.registry.IsAllowed(req.Tool, role) {
		writeError(w, http.StatusForbidden,
			fmt.Sprintf("role %q is not permitted to run tool %q", role, req.Tool))
		return
	}

	var result executor.Result
	if req.Queued {
		job := queue.NewJob(tool, role)
		if err := s.queue.Submit(r.Context(), job); err != nil {
			writeError(w, http.StatusServiceUnavailable,
				fmt.Sprintf("queue rejected job: %v", err))
			return
		}
		// Block until the worker delivers the result or the client disconnects.
		select {
		case result = <-job.Result:
		case <-r.Context().Done():
			writeError(w, http.StatusGatewayTimeout, "client disconnected before result was ready")
			return
		}
	} else {
		result = s.exec.Run(tool)
	}

	// Always persist a log entry — even if the tool failed.
	if logErr := s.log.Write(result, role); logErr != nil {
		s.slog.Warn("log write failed", "err", logErr)
	}

	status := "ok"
	if result.ExitCode != 0 {
		status = "error"
	}

	writeJSON(w, http.StatusOK, RunResponse{
		Status:     status,
		Stdout:     result.Stdout,
		Stderr:     result.Stderr,
		ExitCode:   result.ExitCode,
		Error:      result.Error,
		DurationMs: result.Duration.Milliseconds(),
	})
}

// -------- helpers --------

// requireRole reads X-Agent-Role, rejects empty values, and returns it.
func requireRole(w http.ResponseWriter, r *http.Request) (string, bool) {
	role := strings.TrimSpace(r.Header.Get("X-Agent-Role"))
	if role == "" {
		writeError(w, http.StatusUnauthorized,
			"X-Agent-Role header is required")
		return "", false
	}
	return role, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, errorResponse{Error: msg})
}

// responseRecorder captures the HTTP status code for request logging.
type responseRecorder struct {
	http.ResponseWriter
	code int
}

func (r *responseRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}
