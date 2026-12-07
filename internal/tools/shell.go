package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"time"
)

// ContainerMount is where WorkDir is mounted inside the sandbox container.
const ContainerMount = "/workspace"

// ShellConfig describes where shell commands run.
//
//   - Container set: `docker exec` into that container (bash, Linux).
//   - Windows host: PowerShell 7 (pwsh).
//   - Linux / macOS host: bash (or sh).
type ShellConfig struct {
	WorkDir        string
	Container      string
	DefaultTimeout time.Duration
}

// Describe is a one-line description for the system prompt.
func (c ShellConfig) Describe() string {
	switch {
	case c.Container != "":
		return fmt.Sprintf("bash inside the Docker sandbox container %q (Linux); its working directory %s is the same folder as the file tools' working directory", c.Container, ContainerMount)
	case runtime.GOOS == "windows":
		return "PowerShell 7 (pwsh) on the Windows host; use PowerShell syntax"
	default:
		return "bash on the " + runtime.GOOS + " host"
	}
}

func (c ShellConfig) build(ctx context.Context, command string) (*exec.Cmd, error) {
	if c.Container != "" {
		return exec.CommandContext(ctx, "docker", "exec", "-w", ContainerMount, c.Container, "bash", "-lc", command), nil
	}
	if runtime.GOOS == "windows" {
		path, err := exec.LookPath("pwsh")
		if err != nil {
			return nil, errors.New("PowerShell 7 (pwsh) was not found in PATH; install it or run the Docker sandbox")
		}
		cmd := exec.CommandContext(ctx, path, "-NoProfile", "-NonInteractive", "-Command",
			"[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; "+command)
		cmd.Dir = c.WorkDir
		return cmd, nil
	}
	sh, err := exec.LookPath("bash")
	if err != nil {
		if sh, err = exec.LookPath("sh"); err != nil {
			return nil, errors.New("neither bash nor sh was found")
		}
	}
	cmd := exec.CommandContext(ctx, sh, "-c", command)
	cmd.Dir = c.WorkDir
	return cmd, nil
}

// RegisterShell adds the shell tool.
func RegisterShell(reg *Registry, cfg ShellConfig) {
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 2 * time.Minute
	}
	reg.Register("shell",
		"Run a shell command and return its combined stdout/stderr and exit code. Environment: "+cfg.Describe()+". Commands run non-interactively with a timeout; do not start interactive programs.",
		`{"type":"object","properties":{
			"command":{"type":"string"},
			"timeout_sec":{"type":"integer","description":"Timeout in seconds (default 120, max 600)"}},
		"required":["command"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Command    string `json:"command"`
				TimeoutSec int    `json:"timeout_sec"`
			}
			if err := decode(args, &a); err != nil {
				return "", err
			}
			if a.Command == "" {
				return "", errors.New("command is empty")
			}
			timeout := cfg.DefaultTimeout
			if a.TimeoutSec > 0 {
				timeout = min(time.Duration(a.TimeoutSec)*time.Second, 10*time.Minute)
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			cmd, err := cfg.build(cctx, a.Command)
			if err != nil {
				return "", err
			}
			cmd.WaitDelay = 2 * time.Second // don't hang on child processes holding the pipes
			var buf bytes.Buffer
			cmd.Stdout = &buf
			cmd.Stderr = &buf
			runErr := cmd.Run()
			out := buf.String()
			switch {
			case errors.Is(cctx.Err(), context.DeadlineExceeded):
				out += fmt.Sprintf("\n[timed out after %s]", timeout)
			case ctx.Err() != nil:
				out += "\n[cancelled]"
			case runErr != nil:
				var ee *exec.ExitError
				if errors.As(runErr, &ee) {
					out += fmt.Sprintf("\n[exit code: %d]", ee.ExitCode())
				} else {
					return out, runErr
				}
			}
			return out, nil
		})
}
