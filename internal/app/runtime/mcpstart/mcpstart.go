// Package mcpstart initializes configured MCP servers with user feedback.
package mcpstart

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/terminalpolicy"
	"github.com/term-llm/term-llm/internal/tooldiscovery"
)

// MCPOptions contains options for enabling MCP servers.
type MCPOptions struct {
	ImplicitSelection bool // Defaults/restores are repaired; explicit per-request selections fail closed.
	PolicyIdentity    string
	LoadConfig        ConfigLoader       // Optional config-loading dependency; nil uses Manager.LoadConfig.
	Overlay           *mcp.ConfigOverlay // Optional per-invocation MCP config overlay.
	Provider          core.Provider
	Model             string
	YoloMode          bool
	ToolDiscovery     config.ToolDiscoveryConfig
}

// EnableMCPServersWithFeedback initializes MCP servers with user feedback.
// Returns the manager (caller must call StopAll) or error if setup failed.
func EnableMCPServersWithFeedback(ctx context.Context, mcpFlag string, engine *engine.Engine, errWriter io.Writer, opts *MCPOptions) (*mcp.Manager, error) {
	identity, explicit := "", true
	var load ConfigLoader
	var overlay *mcp.ConfigOverlay
	if opts != nil {
		identity, explicit, load, overlay = opts.PolicyIdentity, !opts.ImplicitSelection, opts.LoadConfig, opts.Overlay
	}
	load = OverlayLoader(overlay, load)
	prepared, err := PrepareSelection(identity, mcpFlag, explicit, errWriter, load, PrepareOptions{Overlay: overlay})
	if err != nil {
		return nil, err
	}
	return prepared.Enable(ctx, engine, errWriter, opts)
}

func validateConfiguredServers(mcpManager *mcp.Manager, serverNames []string) error {
	available := toNameSet(mcpManager.Config().ServerNames())
	var missing []string
	for _, name := range serverNames {
		if !available[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 1 {
		return fmt.Errorf("MCP server '%s' not configured. Add it with: term-llm mcp add %s", missing[0], missing[0])
	}
	if len(missing) > 1 {
		return fmt.Errorf("MCP servers not configured: %s. Add them with: term-llm mcp add <name>", strings.Join(missing, ", "))
	}
	return mcpManager.ValidateSelection(serverNames)
}

func reportMCPReady(mcpManager *mcp.Manager, remaining []string, errWriter io.Writer, animate, warned bool) error {
	tools := mcpManager.AllTools()
	if len(tools) == 0 {
		if animate && !warned && errWriter != nil {
			fmt.Fprintln(errWriter)
		}
		return fmt.Errorf("MCP servers started but no tools available from: %s", strings.Join(remaining, ", "))
	}
	if errWriter == nil {
		return nil
	}
	var readyServers []string
	for _, name := range remaining {
		if status, _ := mcpManager.ServerStatus(name); status == mcp.StatusReady {
			readyServers = append(readyServers, name)
		}
	}
	if animate && !warned {
		fmt.Fprint(errWriter, "\r")
	}
	fmt.Fprintf(errWriter, "✓ MCP ready: %d tools from %s\n\n", len(tools), strings.Join(readyServers, ", "))
	return nil
}

// enableLoadedServers starts a selection using its already-loaded manager.
func enableLoadedServers(ctx context.Context, mcpManager *mcp.Manager, selection string, bestEffort []string, engine *engine.Engine, errWriter io.Writer, opts *MCPOptions) (*mcp.Manager, error) {
	serverNames := ParseServerList(selection)
	bestEffortSet := toNameSet(bestEffort)
	if opts != nil && opts.Provider != nil {
		mcpManager.SetSamplingProvider(opts.Provider, opts.Model, opts.YoloMode)
	}
	if err := validateConfiguredServers(mcpManager, serverNames); err != nil {
		return nil, err
	}

	// Only repaint startup progress when feedback is an interactive terminal.
	feedbackFile, _ := errWriter.(*os.File)
	animate := terminalpolicy.OutputInteractive(feedbackFile)
	if errWriter != nil {
		if animate {
			fmt.Fprintf(errWriter, "Starting MCP: %s", strings.Join(serverNames, ", "))
		} else {
			fmt.Fprintf(errWriter, "Starting MCP: %s\n", strings.Join(serverNames, ", "))
		}
	}

	ready := false
	defer func() {
		if !ready {
			mcpManager.StopAll()
		}
	}()

	startedNames, warned, err := startMCPServersWithFeedback(ctx, mcpManager, serverNames, bestEffortSet, errWriter, animate)
	if err != nil {
		return nil, err
	}

	remaining, warned, err := checkMCPServerFailuresWithBestEffort(mcpManager, startedNames, bestEffortSet, errWriter, animate, warned)
	if err != nil {
		return nil, err
	}
	if len(remaining) == 0 {
		if animate && !warned && errWriter != nil {
			fmt.Fprintln(errWriter)
		}
		return nil, fmt.Errorf("MCP servers started but no tools available from: %s", strings.Join(serverNames, ", "))
	}

	// Register every authorised wrapper for execution while the planner owns
	// provider visibility and durable session activation.
	discoveryCfg := config.ToolDiscoveryConfig{}
	if opts != nil {
		discoveryCfg = opts.ToolDiscovery
	}
	if _, err := tooldiscovery.NewPlanner(discoveryCfg, mcpManager, engine); err != nil {
		return nil, fmt.Errorf("configure MCP tool discovery: %w", err)
	}
	if err := reportMCPReady(mcpManager, remaining, errWriter, animate, warned); err != nil {
		return nil, err
	}

	ready = true
	return mcpManager, nil
}

func startMCPServersWithFeedback(ctx context.Context, manager *mcp.Manager, serverNames []string, bestEffort map[string]bool, feedback io.Writer, animate bool) ([]string, bool, error) {
	// Enable all servers (async).
	var enableErrors []string
	var started []string
	warned := false
	for _, server := range serverNames {
		if err := manager.Enable(ctx, server); err != nil {
			if bestEffort[server] && ctx.Err() == nil {
				if feedback != nil {
					if animate && !warned {
						fmt.Fprintln(feedback)
						warned = true
					}
					fmt.Fprintf(feedback, "warning: MCP server %q from --mcp-config skipped: %v\n", server, err)
				}
				continue
			}
			enableErrors = append(enableErrors, fmt.Sprintf("%s: %v", server, err))
			continue
		}
		started = append(started, server)
	}
	if len(enableErrors) > 0 {
		if animate && !warned && feedback != nil {
			fmt.Fprintln(feedback)
		}
		return nil, warned, fmt.Errorf("failed to start MCP servers: %s", strings.Join(enableErrors, "; "))
	}

	if len(started) == 0 {
		return nil, warned, nil
	}

	// Give the manager's 30-second per-server deadline time to settle, but
	// don't wait forever if a transport ignores cancellation.
	if err := WaitForMCPStartup(ctx, manager, started, feedback, animate && !warned, 35*time.Second); err != nil {
		if animate && !warned && feedback != nil {
			fmt.Fprintln(feedback)
		}
		return nil, warned, err
	}
	return started, warned, nil
}

// WaitForMCPStartup waits for each requested server to leave the starting state.
// The extra bound protects callers if a transport never returns after its own deadline.
func WaitForMCPStartup(ctx context.Context, manager interface {
	ServerStatus(string) (mcp.ServerStatus, error)
}, serverNames []string, feedback io.Writer, animate bool, maxWait time.Duration) error {
	spinner := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	spinIdx := 0
	for {
		var starting []string
		for _, name := range serverNames {
			if status, _ := manager.ServerStatus(name); status == mcp.StatusStarting {
				starting = append(starting, name)
			}
		}
		if len(starting) == 0 {
			return nil
		}
		if animate {
			fmt.Fprintf(feedback, "\r%s Starting MCP: %s", spinner[spinIdx], strings.Join(serverNames, ", "))
			spinIdx = (spinIdx + 1) % len(spinner)
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("MCP servers still starting: %s (startup timed out: %w)", strings.Join(starting, ", "), ctx.Err())
			}
			return fmt.Errorf("MCP servers still starting: %s: %w", strings.Join(starting, ", "), ctx.Err())
		case <-timer.C:
			return fmt.Errorf("MCP servers still starting after startup timeout: %s", strings.Join(starting, ", "))
		case <-ticker.C:
		}
	}
}

// ParseServerList splits comma-separated server names and trims whitespace.
func ParseServerList(mcpFlag string) []string {
	var servers []string
	for s := range strings.SplitSeq(mcpFlag, ",") {
		s = strings.TrimSpace(s)
		if s != "" {
			servers = append(servers, s)
		}
	}
	return servers
}
