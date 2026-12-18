package skillfiles

import (
	"errors"
	"fmt"
	"slices"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/filebundle"
	"github.com/term-llm/term-llm/internal/skills"
)

// Request addresses skills by directory name, never by host path. Project
// skills are excluded: a Web request has no authorized project context.
type Request struct {
	Op       string                          `json:"op"`
	Name     string                          `json:"name"`
	Path     string                          `json:"path"`
	NewName  string                          `json:"newName"`
	Files    map[string]*filebundle.WireFile `json:"files"`
	IfMatch  map[string]*string              `json:"ifMatch"`
	Revision string                          `json:"revision"`
	Args     string                          `json:"args"`
}

// Fields each operation accepts, in addition to op.
var operations = map[string][]string{
	"catalog":  {},
	"files":    {"name"},
	"read":     {"name", "path"},
	"create":   {"name", "files"},
	"update":   {"name", "files", "ifMatch"},
	"rename":   {"name", "newName", "revision"},
	"remove":   {"name", "revision"},
	"validate": {"files"},
	"preview":  {"files", "args"},
}

// Apply runs one operation.
func (req Request) Apply(cfg *config.Config) (any, error) {
	if err := req.check(); err != nil {
		return nil, err
	}
	registry, err := newRegistry(cfg)
	if err != nil {
		return nil, errors.New("cannot open the skill registry")
	}
	switch req.Op {
	case "catalog":
		return map[string]any{"skills": registry.FilesCatalog()}, nil
	case "files":
		return registry.SkillFileTree(req.Name)
	case "read":
		return registry.ReadSkillFile(req.Name, req.Path)
	case "rename":
		return registry.RenameSkill(req.Name, req.NewName, req.Revision)
	case "remove":
		return map[string]string{"name": req.Name}, registry.RemoveSkill(req.Name, req.Revision)
	case "create", "update":
		edits, err := filebundle.DecodeEdits(req.Files)
		if err != nil {
			return nil, err
		}
		if req.Op == "create" {
			return registry.CreateSkillFiles(req.Name, edits)
		}
		return registry.UpdateSkillFiles(req.Name, edits, req.IfMatch)
	}
	draft, err := decodeDraft(req.Files)
	if err != nil {
		return nil, err
	}
	if req.Op == "validate" {
		return registry.ValidateDraft(draft), nil
	}
	return registry.PreviewDraft(draft, req.Args)
}

func (req Request) check() error {
	allowed, ok := operations[req.Op]
	if !ok {
		return fmt.Errorf("%w: unknown op %q", filebundle.ErrInvalid, req.Op)
	}
	for field, present := range map[string]bool{
		"name": req.Name != "", "path": req.Path != "", "newName": req.NewName != "", "files": req.Files != nil,
		"ifMatch": req.IfMatch != nil, "revision": req.Revision != "", "args": req.Args != "",
	} {
		if present && !slices.Contains(allowed, field) {
			return fmt.Errorf("%w: %s doesn't accept %s", filebundle.ErrInvalid, req.Op, field)
		}
	}
	if slices.Contains(allowed, "name") && req.Name == "" {
		return fmt.Errorf("%w: %s requires name", filebundle.ErrInvalid, req.Op)
	}
	return nil
}

func decodeDraft(files map[string]*filebundle.WireFile) (map[string][]byte, error) {
	edits, err := filebundle.DecodeEdits(files)
	if err != nil {
		return nil, err
	}
	draft := make(map[string][]byte, len(edits))
	for file, edit := range edits {
		if edit == nil {
			return nil, fmt.Errorf("%w: a draft can't delete %q", filebundle.ErrInvalid, file)
		}
		draft[file] = edit.Data
	}
	return draft, nil
}

// The editor sees the same user-scope skills as a chat without a project,
// with the configured model-invocation policy.
func newRegistry(cfg *config.Config) (*skills.Registry, error) {
	var registryCfg skills.RegistryConfig
	if cfg != nil {
		registryCfg = skills.RegistryConfig{
			AutoInvoke:            cfg.Skills.AutoInvoke,
			IncludeEcosystemPaths: cfg.Skills.IncludeEcosystemPaths,
			NeverAuto:             cfg.Skills.NeverAuto,
		}
	}
	return skills.NewRegistry(registryCfg)
}
