// Package registry loads and validates tool definitions from a JSON config file,
// and enforces the role-based permission model.
package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

// ToolDef describes a single executable tool and its security constraints.
type ToolDef struct {
	// Name is the unique identifier used by callers (e.g. "run_tests").
	Name string `json:"name"`

	// Command is the binary that will be executed (e.g. "pytest", "go").
	// Must be resolvable via PATH or an absolute path.
	Command string `json:"command"`

	// Args are the default arguments appended to Command.
	Args []string `json:"args"`

	// Timeout is the maximum execution time in seconds.
	// Defaults to 30 if not set.
	Timeout int `json:"timeout"`

	// WorkingDir is the directory the command runs in.
	// Empty means the server's working directory is inherited.
	WorkingDir string `json:"working_dir"`

	// AllowedRoles lists the roles that may invoke this tool.
	// Use "*" to allow any authenticated role.
	AllowedRoles []string `json:"allowed_roles"`

	// Env is overlaid on top of the inherited environment (or used exclusively
	// when RestrictEnv is true).
	Env map[string]string `json:"env"`

	// RestrictEnv, when true, clears the parent environment so the tool
	// only sees the variables declared in Env above.  This is the most
	// restrictive sandbox option.
	RestrictEnv bool `json:"restrict_env"`
}

// fileConfig matches the top-level structure of the JSON config file.
type fileConfig struct {
	Tools []ToolDef `json:"tools"`
}

// Registry is a thread-safe store of registered tools.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]ToolDef
}

// New loads tool definitions from the JSON file at path and returns a Registry.
// It returns an error if the file cannot be read, parsed, or contains invalid
// tool definitions (missing name or command).
func New(path string) (*Registry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("registry: read config %q: %w", path, err)
	}

	var cfg fileConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("registry: parse config %q: %w", path, err)
	}

	r := &Registry{tools: make(map[string]ToolDef, len(cfg.Tools))}

	for _, t := range cfg.Tools {
		if t.Name == "" {
			return nil, fmt.Errorf("registry: tool is missing a name: %+v", t)
		}
		if t.Command == "" {
			return nil, fmt.Errorf("registry: tool %q is missing a command", t.Name)
		}
		if _, dup := r.tools[t.Name]; dup {
			return nil, fmt.Errorf("registry: duplicate tool name %q", t.Name)
		}
		if t.Timeout <= 0 {
			t.Timeout = 30 // sensible default
		}
		if t.Args == nil {
			t.Args = []string{}
		}
		if t.Env == nil {
			t.Env = map[string]string{}
		}
		r.tools[t.Name] = t
	}

	return r, nil
}

// Get returns the ToolDef for the given name, or an error if it is not registered.
func (r *Registry) Get(name string) (ToolDef, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	t, ok := r.tools[name]
	if !ok {
		return ToolDef{}, fmt.Errorf("registry: tool %q is not registered", name)
	}
	return t, nil
}

// List returns all registered tools in an unspecified order.
func (r *Registry) List() []ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]ToolDef, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	return out
}

// Len returns the number of registered tools.
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.tools)
}

// IsAllowed reports whether role is permitted to execute the named tool.
// Returns false for unknown tools.
func (r *Registry) IsAllowed(toolName, role string) bool {
	t, err := r.Get(toolName)
	if err != nil {
		return false
	}
	for _, ar := range t.AllowedRoles {
		if ar == "*" || ar == role {
			return true
		}
	}
	return false
}
