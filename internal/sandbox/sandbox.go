// Package sandbox enforces pre-execution constraints on tool commands.
//
// Design: the sandbox is intentionally lightweight and stateless.
// Its job is to reject obviously unsafe executions (unknown command, missing
// working directory) before the executor ever touches the OS.  Deeper kernel-
// level isolation (namespaces, seccomp) would require root and is out of scope
// for this single-binary distribution.
package sandbox

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/example/ai-tool-runner/internal/registry"
)

// Sandbox holds the set of commands that are permitted to execute.
type Sandbox struct {
	// allowedCmds maps binary names/paths to struct{} for O(1) lookup.
	// An empty map means every command registered in the config is allowed
	// (i.e., the registry itself acts as the allowlist).
	allowedCmds map[string]struct{}
}

// New creates a Sandbox.  commands is the explicit allowlist of binary names;
// pass the full list of commands found in the registry so the sandbox mirrors
// what the registry permits.
func New(commands []string) *Sandbox {
	sb := &Sandbox{
		allowedCmds: make(map[string]struct{}, len(commands)),
	}
	for _, c := range commands {
		sb.allowedCmds[c] = struct{}{}
	}
	return sb
}

// Validate checks whether tool is safe to run.  It verifies:
//  1. The binary is in the allowlist.
//  2. The binary exists and is resolvable via PATH.
//  3. The working directory exists (when explicitly set).
//
// Validate does NOT execute anything.
func (sb *Sandbox) Validate(tool registry.ToolDef) error {
	// 1. Command allowlist.
	if _, ok := sb.allowedCmds[tool.Command]; !ok {
		return fmt.Errorf("sandbox: command %q is not in the allowlist", tool.Command)
	}

	// 2. Binary must be resolvable — catch misconfigured PATH early.
	if _, err := exec.LookPath(tool.Command); err != nil {
		return fmt.Errorf("sandbox: command %q not found in PATH: %w", tool.Command, err)
	}

	// 3. Working directory must exist when explicitly specified.
	if tool.WorkingDir != "" {
		if info, err := os.Stat(tool.WorkingDir); err != nil {
			return fmt.Errorf("sandbox: working_dir %q: %w", tool.WorkingDir, err)
		} else if !info.IsDir() {
			return fmt.Errorf("sandbox: working_dir %q is not a directory", tool.WorkingDir)
		}
	}

	return nil
}

// Apply sets the working directory and environment on cmd according to the
// tool's sandbox constraints.  Call this after exec.Command() and before
// cmd.Start() / cmd.Run().
func (sb *Sandbox) Apply(cmd *exec.Cmd, tool registry.ToolDef) {
	// Working directory isolation.
	if tool.WorkingDir != "" {
		cmd.Dir = tool.WorkingDir
	}

	if tool.RestrictEnv {
		// Build a minimal, explicit environment — nothing leaks from the parent.
		env := make([]string, 0, len(tool.Env))
		for k, v := range tool.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	} else {
		// Inherit the parent environment and overlay tool-specific overrides.
		// This is the permissive default and suitable for most dev/CI tools.
		env := os.Environ()
		for k, v := range tool.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}

	// Platform-specific attributes (process group, etc.) are set by
	// setProcAttr defined in process_linux.go / process_other.go.
	setProcAttr(cmd)
}
