package swarm

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/term-llm/term-llm/internal/agents"
)

// MaxMembers is the largest roster a single swarm may launch.
const MaxMembers = 128

var memberName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)

// BuildPlan validates the swarm inputs and expands them into an ordered roster.
// Model selection beyond explicit overrides belongs to the agent runner.
func BuildPlan(ctx context.Context, opts Options) (Plan, error) {
	if err := ctx.Err(); err != nil {
		return Plan{}, err
	}
	if opts.Concurrency < 0 || opts.Concurrency > MaxMembers {
		return Plan{}, fmt.Errorf("swarm concurrency must be between 0 and %d", MaxMembers)
	}
	if opts.MaxTurns < 0 {
		return Plan{}, fmt.Errorf("swarm max-turns must not be negative")
	}

	var spec manifest
	var source string
	if opts.File != "" {
		if opts.Agent != "" || opts.Prompt != "" || opts.Count != 0 {
			return Plan{}, fmt.Errorf("a swarm manifest cannot be combined with an agent, prompt, or count")
		}
		var err error
		spec, source, err = loadManifest(ctx, opts.File)
		if err != nil {
			return Plan{}, err
		}
	} else {
		agent := opts.Agent
		if agent == "" {
			agent = "developer"
		}
		spec.Agents = []Assignment{{Agent: agent, Prompt: opts.Prompt, Count: opts.Count}}
	}

	members, err := expandSwarmMembers(spec.Agents, strings.TrimSpace(opts.Model))
	if err != nil {
		return Plan{}, err
	}
	tools, err := selectSwarmTools(spec.Tools, opts.Tools)
	if err != nil {
		return Plan{}, err
	}
	return Plan{Members: members, Tools: tools, Source: source}, nil
}

func expandSwarmMembers(assignments []Assignment, fallback string) ([]Member, error) {
	if len(assignments) == 0 {
		return nil, fmt.Errorf("swarm must contain at least one assignment")
	}
	var members []Member
	taken := make(map[string]bool)
	for i, assignment := range assignments {
		name := assignment.Agent
		if name != strings.TrimSpace(name) || strings.HasPrefix(name, "@") || !agents.IsSafeLookupName(name) {
			return nil, fmt.Errorf("swarm assignment %d: invalid agent name %q", i+1, name)
		}
		if strings.TrimSpace(assignment.Prompt) == "" {
			return nil, fmt.Errorf("swarm assignment %d: prompt must not be blank", i+1)
		}
		count := assignment.Count
		if count < 0 {
			return nil, fmt.Errorf("swarm assignment %d: count must be positive", i+1)
		}
		if count == 0 {
			count = 1
		}
		if count > MaxMembers-len(members) {
			return nil, fmt.Errorf("swarm cannot exceed %d members", MaxMembers)
		}
		if assignment.Name != "" {
			if reservedName(assignment.Name) {
				return nil, fmt.Errorf("swarm assignment %d: name %q is reserved", i+1, assignment.Name)
			}
			if !memberName.MatchString(assignment.Name) {
				return nil, fmt.Errorf("swarm assignment %d: name %q must start with a letter and use at most 32 letters, digits, - or _", i+1, assignment.Name)
			}
			if count != 1 {
				return nil, fmt.Errorf("swarm assignment %d: a named member cannot have a count", i+1)
			}
		}
		model := strings.TrimSpace(assignment.Model)
		if model == "" {
			model = fallback
		}
		for j := 0; j < count; j++ {
			id := cmp.Or(assignment.Name, fmt.Sprintf("w%02d", len(members)+1))
			if taken[strings.ToLower(id)] {
				return nil, fmt.Errorf("swarm assignment %d: member name %q is already in use", i+1, id)
			}
			taken[strings.ToLower(id)] = true
			members = append(members, Member{
				ID:     id,
				Agent:  name,
				Model:  model,
				Prompt: assignment.Prompt,
			})
		}
	}
	return members, nil
}

// selectSwarmTools gives every swarm the board plus any custom tools it declares.
// Only the CLI passes an override, which selects exactly the named tools.
func selectSwarmTools(declared []Definition, override []string) ([]Definition, error) {
	if err := validateTools(declared); err != nil {
		return nil, fmt.Errorf("swarm manifest tools: %w", err)
	}
	if override == nil {
		selected := []Definition{{Name: "board_read"}, {Name: "board_post"}}
		for _, def := range declared {
			if !isSwarmBoardTool(def.Name) {
				selected = append(selected, def)
			}
		}
		return selected, nil
	}

	byName := make(map[string]Definition, len(declared))
	for _, def := range declared {
		byName[def.Name] = def
	}
	selected := make([]Definition, 0, len(override))
	for _, name := range override {
		def, ok := byName[name]
		if !ok {
			def = Definition{Name: name}
		}
		selected = append(selected, def)
	}
	if err := validateTools(selected); err != nil {
		return nil, fmt.Errorf("swarm tool override: %w", err)
	}
	return selected, nil
}
