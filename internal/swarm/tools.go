package swarm

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/schema"
)

// Swarm tools are advertised as provider function tools.
var swarmToolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func isSwarmBoardTool(name string) bool {
	return name == "board_read" || name == "board_post"
}

func validateTools(defs []Definition) error {
	seen := make(map[string]bool, len(defs))
	for _, def := range defs {
		if !swarmToolName.MatchString(def.Name) {
			return fmt.Errorf("invalid swarm tool name %q: use 1–64 letters, digits, underscores, or hyphens", def.Name)
		}
		if seen[def.Name] {
			return fmt.Errorf("duplicate swarm tool %q", def.Name)
		}
		seen[def.Name] = true

		nameOnly := def.Description == "" && def.Parameters == nil
		if isSwarmBoardTool(def.Name) {
			if !nameOnly {
				return fmt.Errorf("cannot redefine built-in swarm tool %q", def.Name)
			}
			continue
		}
		if nameOnly {
			return fmt.Errorf("unknown swarm tool %q", def.Name)
		}
		if strings.TrimSpace(def.Description) == "" {
			return fmt.Errorf("swarm tool %q requires a description", def.Name)
		}
		if kind, _ := def.Parameters["type"].(string); kind != "object" {
			return fmt.Errorf("swarm tool %q parameters must be a JSON Schema with root type object", def.Name)
		}
		if _, err := schema.NewOutputValidator(def.Parameters); err != nil {
			return fmt.Errorf("swarm tool %q parameters: %w", def.Name, err)
		}
	}
	return nil
}

// toolsFor binds the validated plan's tool definitions to a member in order.
func (env *Env) toolsFor(m Member, defs []Definition) []core.Tool {
	if len(defs) == 0 {
		return nil
	}
	tools := make([]core.Tool, 0, len(defs))
	for _, def := range defs {
		if isSwarmBoardTool(def.Name) {
			tools = append(tools, env.Board.tool(def.Name, m.ID))
		} else {
			tools = append(tools, env.JS.tool(def, m.ID))
		}
	}
	return tools
}
