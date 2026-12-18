package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/filebundle"
	"gopkg.in/yaml.v3"
)

// SkillSummary is native metadata parsed from SKILL.md.
type SkillSummary struct {
	Name           string `json:"name"`
	Description    string `json:"description,omitempty"`
	UserInvocable  bool   `json:"userInvocable"`
	ModelInvocable bool   `json:"modelInvocable"`
	ArgumentHint   string `json:"argumentHint,omitempty"`
	Execution      string `json:"execution,omitempty"`
	Agent          string `json:"agent,omitempty"`
	Model          string `json:"model,omitempty"`
	// Nil when unrestricted; empty when the skill allows no tools.
	AllowedTools *[]string `json:"allowedTools,omitzero"`
	MCP          []string  `json:"mcp,omitempty"`
	Tools        []string  `json:"tools,omitempty"`
}

// CatalogEntry describes one skill directory. Name is the directory name
// used by the files API. Malformed skills report Error instead of metadata.
type CatalogEntry struct {
	SkillSummary
	Source   string `json:"source"`
	Editable bool   `json:"editable"`
	Shadowed bool   `json:"shadowed,omitempty"`
	Error    string `json:"error,omitempty"`
}

// SkillValidation reports whether a draft would load as a native skill.
type SkillValidation struct {
	Valid bool          `json:"valid"`
	Error string        `json:"error,omitempty"`
	Skill *SkillSummary `json:"skill,omitzero"`
}

// SkillPreview is a draft's metadata and expanded activation instructions.
type SkillPreview struct {
	Skill        SkillSummary `json:"skill"`
	Instructions string       `json:"instructions"`
}

// FilesCatalog lists every skill directory in precedence order, including
// malformed and model-only skills. Only the first directory of each name is
// addressable, exactly as the files API resolves it; lower-precedence copies
// are omitted even when the first can't be opened.
func (r *Registry) FilesCatalog() []CatalogEntry {
	skillFilesMu.RLock()
	defer skillFilesMu.RUnlock()
	var catalog []CatalogEntry
	seenDirs, claimed := map[string]bool{}, map[string]bool{}
	for _, sp := range r.paths() {
		entries, err := os.ReadDir(sp.path)
		if err != nil {
			continue
		}
		for _, dirEntry := range entries {
			name := dirEntry.Name()
			if !isSkillLookupName(name) || seenDirs[name] {
				continue
			}
			entry, skill, ok := r.catalogEntry(sp, name)
			if !ok {
				continue
			}
			seenDirs[name] = true
			if skill != nil {
				entry.Shadowed = claimed[skill.Name]
				claimed[skill.Name] = true
			}
			catalog = append(catalog, entry)
		}
	}
	slices.SortStableFunc(catalog, func(a, b CatalogEntry) int { return strings.Compare(a.Name, b.Name) })
	return catalog
}

func (r *Registry) catalogEntry(sp searchPath, name string) (CatalogEntry, *Skill, bool) {
	entry := CatalogEntry{Source: sp.source.SourceName(), Editable: sp.editable}
	scope, err := openDiskSkillFiles(sp, name, false)
	if errors.Is(err, fs.ErrNotExist) {
		return entry, nil, false
	}
	var skill *Skill
	if err == nil {
		var file filebundle.File
		file, err = scope.ReadLimit(scope.manifest, maxManifestBytes)
		scope.Close()
		if err == nil {
			skill, entry.SkillSummary, err = r.inspectManifest(name, file.Data, sp.editable)
		}
	}
	if err != nil {
		entry.Error = strings.TrimPrefix(err.Error(), filebundle.ErrInvalid.Error()+": ")
	}
	entry.Name = name
	return entry, skill, true
}

// maxManifestBytes bounds SKILL.md for the editor and catalog; skills meant
// for a model's context are far smaller.
const maxManifestBytes = 1 << 20

// maxPreviewBytes bounds expanded preview instructions.
const maxPreviewBytes = 4 << 20

// inspectAuthored is inspectManifest plus checks for newly written manifests:
// bounded size and a closed frontmatter block. Discovery stays lenient.
func (r *Registry) inspectAuthored(dir string, data []byte, matchDir bool) (*Skill, SkillSummary, error) {
	if len(data) > maxManifestBytes {
		return nil, SkillSummary{}, fmt.Errorf("%w: %s is limited to %d KiB", filebundle.ErrInvalid, skillManifestName, maxManifestBytes>>10)
	}
	if _, _, closed, err := splitFrontmatterClosed(string(data)); err == nil && !closed {
		return nil, SkillSummary{}, fmt.Errorf("%w: frontmatter must end with a --- line", filebundle.ErrInvalid)
	}
	return r.inspectManifest(dir, data, matchDir)
}

// inspectNewBundle validates a complete bundle as create would.
func (r *Registry) inspectNewBundle(dir string, files map[string]*filebundle.Edit) (*Skill, SkillSummary, error) {
	if err := filebundle.ValidateEdits(files, skillManifestName, true); err != nil {
		return nil, SkillSummary{}, err
	}
	if err := filebundle.CheckLimits(nil, files); err != nil {
		return nil, SkillSummary{}, err
	}
	return r.inspectAuthored(dir, files[skillManifestName].Data, dir != "")
}

// inspectManifest parses SKILL.md like discovery and applies activation
// checks. Saved user skills must also match their directory name.
func (r *Registry) inspectManifest(dir string, data []byte, matchDir bool) (*Skill, SkillSummary, error) {
	invalid := func(err error) (*Skill, SkillSummary, error) {
		return nil, SkillSummary{}, fmt.Errorf("%w: %w", filebundle.ErrInvalid, err)
	}
	skill, err := ParseSkillMDContent(string(data), true)
	if err != nil {
		return invalid(err)
	}
	if skill.Name == "" {
		skill.Name = dir
	}
	if err := skill.Validate(); err != nil {
		return invalid(err)
	}
	if matchDir && skill.Name != dir {
		return invalid(fmt.Errorf("frontmatter name %q must match the directory %q", skill.Name, dir))
	}
	metadata, err := InvocationFor(skill)
	if err != nil {
		return invalid(err)
	}
	summary := SkillSummary{
		Name:           skill.Name,
		Description:    skill.Description,
		UserInvocable:  metadata.UserInvocable,
		ModelInvocable: r.ModelInvocationEnabled() && !metadata.DisableModelInvocation && !r.IsNeverAuto(skill.Name),
		ArgumentHint:   metadata.ArgumentHint,
		Execution:      metadata.Execution.String(),
		Agent:          metadata.Agent,
		Model:          metadata.Model,
		MCP:            skill.MCP,
	}
	if skill.AllowedToolsPresent {
		summary.AllowedTools = &skill.AllowedTools
	}
	for _, tool := range skill.Tools {
		if err := tool.Validate(); err != nil {
			return invalid(err)
		}
		summary.Tools = append(summary.Tools, tool.Name)
	}
	return skill, summary, nil
}

// ValidateDraft checks an unsaved bundle as create would, without the disk.
func (r *Registry) ValidateDraft(files map[string][]byte) SkillValidation {
	_, summary, err := r.inspectDraft(files)
	if err != nil {
		return SkillValidation{Error: strings.TrimPrefix(err.Error(), filebundle.ErrInvalid.Error()+": ")}
	}
	return SkillValidation{Valid: true, Skill: &summary}
}

// PreviewDraft expands arguments and renders the instructions a model would
// receive after saving. It runs no scripts and connects no MCP servers.
func (r *Registry) PreviewDraft(files map[string][]byte, args string) (SkillPreview, error) {
	skill, summary, err := r.inspectDraft(files)
	if err != nil {
		return SkillPreview{}, err
	}
	// Bound the one-pass expansion before allocating: each placeholder
	// expands to at most the raw arguments. Divide rather than multiply so
	// the guard can't overflow a 32-bit int.
	uses := max(1, len(invocationArgumentPattern.FindAllStringIndex(skill.Body, -1)))
	if budget := maxPreviewBytes - len(skill.Body); budget < 0 || (len(args) > 0 && uses > budget/len(args)) {
		return SkillPreview{}, fmt.Errorf("%w: expanded instructions would exceed %d MiB", filebundle.ErrInvalid, maxPreviewBytes>>20)
	}
	if skill.Body, err = ExpandInvocationArguments(skill.Body, args); err != nil {
		return SkillPreview{}, fmt.Errorf("%w: arguments: %w", filebundle.ErrInvalid, err)
	}
	if root, err := r.editableSkillRoot(); err == nil {
		skill.SourcePath = filepath.Join(root, skill.Name)
	}
	for file := range files {
		dir, base := path.Split(file)
		switch dir {
		case "references/":
			skill.References = append(skill.References, base)
		case "scripts/":
			skill.Scripts = append(skill.Scripts, base)
		case "assets/":
			skill.Assets = append(skill.Assets, base)
		}
	}
	for _, list := range [][]string{skill.References, skill.Scripts, skill.Assets} {
		slices.Sort(list)
	}
	return SkillPreview{Skill: summary, Instructions: GenerateActivationResponse(skill, "")}, nil
}

func (r *Registry) inspectDraft(files map[string][]byte) (*Skill, SkillSummary, error) {
	edits := make(map[string]*filebundle.Edit, len(files))
	for file, data := range files {
		edits[file] = &filebundle.Edit{Data: data}
	}
	return r.inspectNewBundle("", edits)
}

// renameManifest replaces a frontmatter name equal to oldName in place,
// preserving quoting, comments and the rest of the file.
func renameManifest(data []byte, oldName, newName string) ([]byte, error) {
	content := string(data)
	frontmatter, _, err := splitFrontmatter(content, false)
	var root yaml.Node
	if err != nil || yaml.Unmarshal([]byte(frontmatter), &root) != nil {
		return data, nil // validation reports the malformed manifest
	}
	var value *yaml.Node
	if mapping := yamlDocumentRoot(&root); mapping != nil && mapping.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(mapping.Content); i += 2 {
			if mapping.Content[i].Value == "name" {
				value = mapping.Content[i+1]
			}
		}
	}
	if value == nil || value.Value == newName {
		return data, nil
	}
	if value.Value != oldName {
		return nil, fmt.Errorf("%w: frontmatter name %q doesn't match %q; update %s first", filebundle.ErrInvalid, value.Value, oldName, skillManifestName)
	}
	lines := strings.SplitAfter(content, "\n")
	opening := slices.IndexFunc(lines, func(line string) bool { return strings.TrimSpace(line) == "---" })
	if index := opening + value.Line; opening >= 0 && index < len(lines) {
		line := lines[index]
		start := len(string([]rune(line)[:min(value.Column-1, len([]rune(line)))]))
		if offset := strings.Index(line[start:], oldName); offset >= 0 {
			at := start + offset
			lines[index] = line[:at] + newName + line[at+len(oldName):]
			return []byte(strings.Join(lines, "")), nil
		}
	}
	return nil, fmt.Errorf("%w: cannot rewrite the frontmatter name; update %s first", filebundle.ErrInvalid, skillManifestName)
}
