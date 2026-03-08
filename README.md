# ai-tool-runner

A secure, observable HTTP service that lets AI agents execute predefined system tools — and nothing else.

## Design Goals

| Goal | Mechanism |
|---|---|
| Security | Command allowlist, role-based permissions, working-dir isolation, optional env restriction |
| Observability | Structured JSONL execution log + slog request log |
| Determinism | Optional sequential task queue (one worker, no parallelism) |
| Minimal deps | Pure Go stdlib — no external packages |
| Single binary | `go build -ldflags="-s -w"` |

---

## Project Structure

```
ai-tool-runner/
├── cmd/
│   └── server/
│       └── main.go          # entrypoint: flags, wiring, graceful shutdown
├── internal/
│   ├── registry/
│   │   └── registry.go      # load tools.json, role-based permission checks
│   ├── executor/
│   │   └── executor.go      # run tools via exec.Command, enforce timeout
│   ├── sandbox/
│   │   ├── sandbox.go       # validate + apply working-dir / env constraints
│   │   ├── process_linux.go # Linux: process-group isolation (SIGKILL tree)
│   │   └── process_other.go # other platforms: single-process kill
│   ├── logger/
│   │   └── logger.go        # append-only JSONL execution log
│   ├── queue/
│   │   └── queue.go         # buffered sequential task queue
│   └── api/
│       └── api.go           # REST handlers (POST /run, GET /tools, GET /logs)
├── configs/
│   └── tools.json           # tool definitions
├── logs/                    # JSONL execution logs (gitignored)
├── go.mod
├── Makefile
└── README.md
```

---

## Quick Start

### Prerequisites

- Go 1.22 or later

### Build

```bash
go mod tidy
go build -ldflags="-s -w" -o ai-tool-runner ./cmd/server
```

Or via Make:

```bash
make build
```

### Run

```bash
./ai-tool-runner \
  -config configs/tools.json \
  -log    logs/executions.jsonl \
  -addr   :8080
```

All flags have defaults so `./ai-tool-runner` works out of the box.

---

## Configuration

Tools are defined in `configs/tools.json`:

```json
{
  "tools": [
    {
      "name":          "run_tests",
      "command":       "go",
      "args":          ["test", "-v", "./..."],
      "timeout":       120,
      "working_dir":   "",
      "allowed_roles": ["developer_ai", "deploy_ai"],
      "env":           { "CGO_ENABLED": "0" },
      "restrict_env":  false
    }
  ]
}
```

| Field | Description |
|---|---|
| `name` | Unique identifier used in API requests |
| `command` | Binary name (resolved via PATH) or absolute path |
| `args` | Default arguments passed to the command |
| `timeout` | Maximum execution time in seconds (default: 30) |
| `working_dir` | Working directory for the process; empty = inherit server cwd |
| `allowed_roles` | Roles that may invoke this tool; `"*"` allows any role |
| `env` | Environment variable overrides |
| `restrict_env` | `true` = strip parent env; tool only sees vars listed in `env` |

---

## Permission Model

Every HTTP request must include an `X-Agent-Role` header:

```
X-Agent-Role: developer_ai
```

Built-in role suggestions:

| Role | Typical tools |
|---|---|
| `architect_ai` | `list_files`, `disk_usage` (read-only) |
| `developer_ai` | `build`, `run_tests` |
| `deploy_ai` | `deploy`, `build`, `run_tests` |

Roles are checked against each tool's `allowed_roles` list.  The server is stateless — add as many role names as you need.

---

## REST API

### `POST /run` — execute a tool

**Request**

```bash
curl -X POST http://localhost:8080/run \
     -H "Content-Type: application/json" \
     -H "X-Agent-Role: developer_ai" \
     -d '{"tool": "run_tests"}'
```

**Request body**

```json
{
  "tool":   "run_tests",
  "queued": false
}
```

`queued: true` routes through the sequential task queue instead of running immediately in the request goroutine.

**Response**

```json
{
  "status":      "ok",
  "stdout":      "ok  github.com/example/ai-tool-runner/...\n",
  "stderr":      "",
  "exit_code":   0,
  "duration_ms": 1234
}
```

`status` is `"ok"` when `exit_code == 0`, otherwise `"error"`.

---

### `GET /tools` — list registered tools

```bash
curl http://localhost:8080/tools \
     -H "X-Agent-Role: architect_ai"
```

```json
{
  "tools": [
    {
      "name":          "run_tests",
      "command":       "go",
      "args":          ["test", "-v", "./..."],
      "timeout":       120,
      "allowed_roles": ["developer_ai", "deploy_ai"],
      ...
    }
  ]
}
```

---

### `GET /logs` — execution history

```bash
curl http://localhost:8080/logs \
     -H "X-Agent-Role: architect_ai"
```

```json
{
  "logs": [
    {
      "tool_name":   "run_tests",
      "role":        "developer_ai",
      "start_time":  "2026-03-08T12:00:00Z",
      "end_time":    "2026-03-08T12:00:01Z",
      "duration_ms": 1234,
      "exit_code":   0,
      "stdout":      "...",
      "stderr":      ""
    }
  ]
}
```

---

### `GET /health` — liveness probe (no auth)

```bash
curl http://localhost:8080/health
```

```json
{
  "queue_cap":   64,
  "queue_depth": 0,
  "status":      "ok",
  "tools":       5
}
```

---

## Security Model

### What is protected

- **Command allowlist** — only binaries registered in `tools.json` can be called; no ad-hoc shell injection.
- **Role permissions** — each tool declares which roles may invoke it; mismatched roles get HTTP 403.
- **Timeout enforcement** — every tool has a hard timeout; on Linux the entire process group is killed, preventing zombie children.
- **Environment isolation** — `restrict_env: true` strips the parent environment; tools only see the vars you declare.
- **Working directory isolation** — tools run in a configured directory; they cannot escape via relative paths (though they can still access the full filesystem unless OS-level namespacing is added).

### What is NOT protected (future work)

- Filesystem namespace isolation (requires Linux namespaces / rootless containers)
- Syscall filtering (seccomp / AppArmor)
- Network namespace isolation
- Resource limits (cgroups v2)
- mTLS / signed API tokens (add an API gateway or reverse proxy)

---

## Logs

Every execution is appended to `logs/executions.jsonl` in JSONL format — one JSON object per line.  You can stream, grep, or pipe it to any observability stack:

```bash
# tail live executions
tail -f logs/executions.jsonl | jq .

# find all failures
jq 'select(.exit_code != 0)' logs/executions.jsonl

# aggregate by tool
jq -s 'group_by(.tool_name) | map({tool: .[0].tool_name, count: length})' logs/executions.jsonl
```

---

## Make targets

```
make build   build the binary
make run     build + start server
make tidy    go mod tidy
make lint    go vet ./...
make test    go test -race -count=1 ./...
make clean   remove binary and logs
```
