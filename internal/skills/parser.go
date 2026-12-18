package skills

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"gopkg.in/yaml.v3"
)

// frontmatterData holds the raw frontmatter fields for parsing.
type frontmatterData struct {
	Name          string            `yaml:"name"`
	Description   string            `yaml:"description"`
	License       string            `yaml:"license,omitempty"`
	Compatibility string            `yaml:"compatibility,omitempty"`
	AllowedTools  any               `yaml:"allowed-tools,omitempty"` // Can be string, list, or nil
	MCP           any               `yaml:"mcp,omitempty"`           // Can be string, list, or nil
	Metadata      map[string]string `yaml:"metadata,omitempty"`
	Tools         []SkillToolDef    `yaml:"tools,omitempty"`
	CodeMode      *CodeModeManifest `yaml:"code-mode,omitempty"`
}

// ParseSkillMD parses a SKILL.md file and returns a Skill.
// The loadBody parameter controls whether to load the full Markdown body.
func ParseSkillMD(path string, loadBody bool) (*Skill, error) {
	if !loadBody {
		frontmatter, err := readSkillMDFrontmatter(path)
		if err != nil {
			return nil, err
		}
		return parseSkillFrontmatter(frontmatter, "", false)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read SKILL.md: %w", err)
	}

	return ParseSkillMDContent(string(data), true)
}

// ParseSkillMDContent parses SKILL.md content from a string.
func ParseSkillMDContent(content string, loadBody bool) (*Skill, error) {
	// Split frontmatter and body
	frontmatter, body, err := splitFrontmatter(content, loadBody)
	if err != nil {
		return nil, err
	}

	return parseSkillFrontmatter(frontmatter, body, loadBody)
}

func parseSkillFrontmatter(frontmatter, body string, loadBody bool) (*Skill, error) {
	// Parse frontmatter once into a YAML node. Decoding the already-parsed node
	// into typed fields avoids reparsing the same bytes just to collect extras.
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &root); err != nil {
		return nil, fmt.Errorf("parse frontmatter: %w", err)
	}
	frontmatterNode := yamlDocumentRoot(&root)

	// Decode frontmatter into known fields
	var fm frontmatterData
	if err := frontmatterNode.Decode(&fm); err != nil {
		return nil, fmt.Errorf("parse frontmatter: %w", err)
	}

	extras, err := extractExtrasFromNode(frontmatterNode)
	if err != nil {
		return nil, fmt.Errorf("parse frontmatter extras: %w", err)
	}

	mcpServers, err := parseMCP(fm.MCP)
	if err != nil {
		return nil, err
	}

	// Build the skill
	skill := &Skill{
		Name:          fm.Name,
		Description:   fm.Description,
		License:       fm.License,
		Compatibility: fm.Compatibility,
		MCP:           mcpServers,
		Metadata:      fm.Metadata,
		Extras:        extras,
		loaded:        loadBody,
		Tools:         fm.Tools,
		CodeMode:      fm.CodeMode,
	}

	// Validate code-mode manifest if present.
	if skill.CodeMode != nil {
		if err := skill.CodeMode.Validate(); err != nil {
			return nil, err
		}
	}

	// Parse allowed-tools from various formats while preserving whether the field
	// was omitted. An explicit empty allowlist means no callable tools.
	skill.AllowedToolsPresent = yamlMappingHasKey(frontmatterNode, "allowed-tools")
	skill.AllowedTools = parseAllowedTools(fm.AllowedTools)
	if skill.AllowedToolsPresent && skill.AllowedTools == nil {
		skill.AllowedTools = []string{}
	}

	// Load body if requested
	if loadBody {
		skill.Body = strings.TrimSpace(body)
	}

	return skill, nil
}

func yamlDocumentRoot(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		return node.Content[0]
	}
	return node
}

func yamlMappingHasKey(node *yaml.Node, key string) bool {
	node = yamlDocumentRoot(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Kind == yaml.ScalarNode && node.Content[i].Value == key {
			return true
		}
	}
	return false
}

// splitFrontmatter extracts YAML frontmatter and Markdown body.
// Frontmatter must be delimited by --- on its own lines.
func splitFrontmatter(content string, loadBody bool) (frontmatter, body string, err error) {
	frontmatter, body, _, err = splitFrontmatterClosed(content)
	if !loadBody {
		body = ""
	}
	return frontmatter, body, err
}

// splitFrontmatterClosed also reports whether the closing --- was found;
// discovery tolerates a missing one. Lines are unbounded so long lines
// aren't silently dropped.
func splitFrontmatterClosed(content string) (frontmatter, body string, closed bool, err error) {
	opened := false
	var fmLines, bodyLines []string
	for line := range strings.Lines(content) {
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		switch {
		case closed:
			bodyLines = append(bodyLines, line)
		case opened && strings.TrimSpace(line) == "---":
			closed = true
		case opened:
			fmLines = append(fmLines, line)
		case strings.TrimSpace(line) == "---":
			opened = true
		case strings.TrimSpace(line) != "":
			// Skip any leading whitespace/blank lines before frontmatter
			return "", "", false, fmt.Errorf("SKILL.md must start with YAML frontmatter (---)")
		}
	}
	if len(fmLines) == 0 {
		return "", "", false, fmt.Errorf("empty frontmatter in SKILL.md")
	}
	return strings.Join(fmLines, "\n"), strings.Join(bodyLines, "\n"), closed, nil
}

func readSkillMDFrontmatter(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read SKILL.md: %w", err)
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	var fmLines []string
	inFrontmatter := false

	for {
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return "", fmt.Errorf("read SKILL.md: %w", err)
		}
		if err == io.EOF && line == "" {
			break
		}

		line = strings.TrimRight(line, "\r\n")
		trimmed := strings.TrimSpace(line)

		if !inFrontmatter {
			if trimmed == "---" {
				inFrontmatter = true
			} else if trimmed != "" {
				return "", fmt.Errorf("SKILL.md must start with YAML frontmatter (---)")
			}
		} else if trimmed == "---" {
			if len(fmLines) == 0 {
				return "", fmt.Errorf("empty frontmatter in SKILL.md")
			}
			return strings.Join(fmLines, "\n"), nil
		} else {
			fmLines = append(fmLines, line)
		}

		if err == io.EOF {
			break
		}
	}

	if len(fmLines) == 0 {
		return "", fmt.Errorf("empty frontmatter in SKILL.md")
	}
	return strings.Join(fmLines, "\n"), nil
}

// parseAllowedTools handles the various formats for allowed-tools:
// - Space-delimited string (spec): "read write shell"
// - Comma-delimited string (Claude Code): "read, write, shell"
// - YAML list: ["read", "write", "shell"]
func parseAllowedTools(v any) []string {
	if v == nil {
		return nil
	}

	switch val := v.(type) {
	case string:
		// Try comma-delimited first (Claude Code format)
		if strings.Contains(val, ",") {
			parts := strings.Split(val, ",")
			var tools []string
			for _, p := range parts {
				if t := strings.TrimSpace(p); t != "" {
					tools = append(tools, t)
				}
			}
			return tools
		}
		// Fall back to space-delimited (spec format)
		return strings.Fields(val)

	case []any:
		var tools []string
		for _, item := range val {
			if s, ok := item.(string); ok {
				tools = append(tools, s)
			}
		}
		return tools

	case []string:
		return val

	default:
		return nil
	}
}

// parseMCP parses MCP server names from frontmatter, supporting:
//   - YAML list of server name strings: [github, linear] or block sequence
//   - YAML list of agent-style {name: ...} entries: [{name: github}]
//   - Comma-separated string (or single server name): "github, linear"
//   - Null or empty: returns nil
func parseMCP(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	var raw []string
	switch val := v.(type) {
	case string:
		raw = strings.Split(val, ",")
	case []any:
		raw = make([]string, 0, len(val))
		for i, item := range val {
			name, err := parseMCPEntry(i, item)
			if err != nil {
				return nil, err
			}
			raw = append(raw, name)
		}
	default:
		return nil, fmt.Errorf("mcp: expected list or string of server names, got %T", v)
	}

	var out []string
	seen := make(map[string]bool, len(raw))
	for _, item := range raw {
		name := strings.TrimSpace(item)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

func parseMCPEntry(i int, item any) (string, error) {
	switch entry := item.(type) {
	case string:
		if strings.TrimSpace(entry) == "" {
			return "", fmt.Errorf("mcp[%d]: server name must not be empty", i)
		}
		return entry, nil
	case map[string]any:
		name, ok := entry["name"].(string)
		if len(entry) != 1 || !ok || strings.TrimSpace(name) == "" {
			return "", fmt.Errorf("mcp[%d]: expected single non-empty string field \"name\"", i)
		}
		return name, nil
	default:
		return "", fmt.Errorf("mcp[%d]: expected server name string or {name: ...} mapping", i)
	}
}

var standardFrontmatterKeys = map[string]bool{
	"name":          true,
	"description":   true,
	"license":       true,
	"compatibility": true,
	"allowed-tools": true,
	"mcp":           true,
	"metadata":      true,
	"tools":         true,
	"code-mode":     true,
}

// extractExtrasFromNode returns frontmatter keys that are not standard fields.
func extractExtrasFromNode(node *yaml.Node) (map[string]any, error) {
	node = yamlDocumentRoot(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, nil
	}

	var extras map[string]any
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		if keyNode.Kind != yaml.ScalarNode {
			continue
		}
		key := keyNode.Value
		if standardFrontmatterKeys[key] {
			continue
		}

		var value any
		if err := node.Content[i+1].Decode(&value); err != nil {
			return nil, err
		}
		if extras == nil {
			extras = make(map[string]any)
		}
		extras[key] = value
	}
	return extras, nil
}

// LoadFromDir loads a skill from a directory containing SKILL.md.
// If loadBody is false, only metadata is loaded (for discovery).
func LoadFromDir(dir string, source SkillSource, loadBody bool) (*Skill, error) {
	// Try SKILL.md first, then skill.md (with warning). Preserve the historical
	// behavior of falling back to lowercase only when the preferred file is known
	// to be absent, so permission/symlink errors on SKILL.md are surfaced by the
	// open below instead of being masked by skill.md.
	skillPath := filepath.Join(dir, "SKILL.md")
	if _, err := os.Stat(skillPath); os.IsNotExist(err) {
		lowerPath := filepath.Join(dir, "skill.md")
		if _, err := os.Stat(lowerPath); err == nil {
			runtimeoutput.Printf("warning: skill.md should be SKILL.md: %s\n", lowerPath)
			skillPath = lowerPath
		} else {
			return nil, fmt.Errorf("SKILL.md not found in %s", dir)
		}
	}
	return loadFromSkillFile(skillPath, dir, source, loadBody)
}

var skillManifestNames = [...]string{"SKILL.md", "skill.md"}

type skillManifest struct {
	fileName string
	path     string
	info     os.FileInfo
}

func findSkillManifest(dir string) (skillManifest, bool) {
	upperPath := filepath.Join(dir, skillManifestNames[0])
	info, err := os.Stat(upperPath)
	if err == nil {
		if !info.IsDir() {
			return skillManifest{fileName: skillManifestNames[0], path: upperPath, info: info}, true
		}
		return skillManifest{}, false
	}
	if !os.IsNotExist(err) {
		return skillManifest{}, false
	}

	lowerPath := filepath.Join(dir, skillManifestNames[1])
	info, err = os.Stat(lowerPath)
	if err == nil && !info.IsDir() {
		return skillManifest{fileName: skillManifestNames[1], path: lowerPath, info: info}, true
	}
	return skillManifest{}, false
}

func loadFromSkillManifest(dir string, manifest skillManifest, source SkillSource, loadBody bool) (*Skill, error) {
	if manifest.fileName == "skill.md" {
		runtimeoutput.Printf("warning: skill.md should be SKILL.md: %s\n", manifest.path)
	}
	return loadFromSkillFile(manifest.path, dir, source, loadBody)
}

func loadFromSkillFile(skillPath, dir string, source SkillSource, loadBody bool) (*Skill, error) {
	skill, err := ParseSkillMD(skillPath, loadBody)
	if err != nil {
		return nil, err
	}

	// Populate source info.
	skill.Source = source
	skill.SourcePath = dir

	// Derive a name from the directory when older/draft skills omit one.
	// The Agent Skills spec recommends/validates that name matches the parent
	// directory, but some ecosystem repositories contain otherwise usable skills
	// whose frontmatter name differs from the folder name. Discovery should be
	// interoperable and non-noisy, so keep an explicit frontmatter name as the
	// canonical name instead of rejecting the skill during discovery.
	if skill.Name == "" {
		skill.Name = filepath.Base(dir)
	}

	// Discover resources if loading full content
	if loadBody {
		skill.References = discoverFiles(dir, "references")
		skill.Scripts = discoverFiles(dir, "scripts")
		skill.Assets = discoverFiles(dir, "assets")
	}

	return skill, nil
}

// discoverFiles returns files in a subdirectory of the skill root.
func discoverFiles(skillDir, subdir string) []string {
	dir := filepath.Join(skillDir, subdir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var files []string
	for _, entry := range entries {
		if !entry.IsDir() {
			files = append(files, entry.Name())
		}
	}
	return files
}

// IsSkillDir checks if a directory contains a SKILL.md file.
func IsSkillDir(dir string) bool {
	for _, fileName := range skillManifestNames {
		info, err := os.Stat(filepath.Join(dir, fileName))
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}
