// Package swarm adapts the shared swarm runtime to the CLI.
package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/swarm"
)

// Options are captured by the CLI before execution.
type Options = swarm.Options

// Run validates and executes one swarm. Results go to out; invocation errors
// are returned to the caller rather than printed here.
func Run(ctx context.Context, opts swarm.Options, cfg *config.Config, out, _ io.Writer) (err error) {
	plan, err := swarm.BuildPlan(ctx, opts)
	if err != nil {
		return fmt.Errorf("build swarm plan: %w", err)
	}
	r, err := newRunner(cfg)
	if err != nil {
		return fmt.Errorf("create swarm runner: %w", err)
	}
	defer func() {
		// The invocation can be canceled even though runner cleanup still needs to finish.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if shutdownErr := r.Shutdown(cleanupCtx); shutdownErr != nil {
			err = errors.Join(err, fmt.Errorf("shut down swarm runner: %w", shutdownErr))
		}
	}()

	if err := preflight(ctx, cfg, plan); err != nil {
		return fmt.Errorf("swarm: %w", err)
	}

	emit := func(result swarm.Result) error { return writeSwarmResult(out, result) }
	if opts.JSON {
		encoder := json.NewEncoder(out)
		emit = func(result swarm.Result) error { return encoder.Encode(result) }
	}
	return swarm.Execute(ctx, plan, opts.Concurrency, runnerWorker(r, opts), emit)
}

func writeSwarmResult(out io.Writer, result swarm.Result) error {
	label := result.ID + " @" + result.Agent
	model := result.Model
	if model == "" {
		model = result.Provider
	} else if result.Provider != "" && !strings.HasPrefix(model, result.Provider+":") {
		model = result.Provider + ":" + model
	}
	if model != "" {
		label += " (" + model + ")"
	}
	if output := strings.TrimSpace(result.Output); output != "" {
		label += "\n" + output
	}
	if result.Error != "" {
		label += "\nerror: " + result.Error
	}
	_, err := fmt.Fprintln(out, label)
	return err
}
