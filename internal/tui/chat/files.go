package chat

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/sahilm/fuzzy"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

type FileAttachment = uploadstore.LocalAttachment

const maxAttachmentSize = uploadstore.MaxAttachmentBytes

// ExpandUserPath expands a leading ~ or ~/ in user-provided file paths before
// globbing, approval checks, or file reads. Shells do not expand ~ inside the
// TUI command parser, so slash commands need to do it explicitly.
func ExpandUserPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return path, nil
	}
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, `~\`) {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand ~: %w", err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

// AttachFile reads a local attachment after the caller's approval checks.
func AttachFile(path string) (*FileAttachment, error) {
	path, err := ExpandUserPath(path)
	if err != nil {
		return nil, err
	}
	return uploadstore.ReadApprovedLocalAttachment(context.Background(), path)
}

func (m *Model) explicitAttachmentParts() (parts []core.Part, text, display string, fileNames []string) {
	var embedded, labels strings.Builder
	for _, f := range m.files {
		fileNames = append(fileNames, f.Name)
		if f.Audio != nil {
			parts = append(parts, *f.Audio)
			fmt.Fprintf(&labels, "\n\n[Audio attachment: %q]", f.Name)
			continue
		}
		if embedded.Len() == 0 {
			embedded.WriteString("\n\n" + llm.EmbeddedFileIntro + "\n\n")
		}
		embedded.WriteString(llm.FormatEmbeddedFileText(f.Name, "text/plain", f.Content))
	}
	text = embedded.String()
	return parts, text, text + labels.String(), fileNames
}

// FileCompletion represents a file path completion item
type FileCompletion struct {
	Path    string
	Name    string
	IsDir   bool
	RelPath string
}

// FileCompletionSource implements fuzzy.Source for file completions
type FileCompletionSource []FileCompletion

func (f FileCompletionSource) String(i int) string {
	return f[i].Name
}

func (f FileCompletionSource) Len() int {
	return len(f)
}

// ListFiles returns files in a directory for completion
func ListFiles(dir string, query string) []FileCompletion {
	if dir == "" {
		dir = "."
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil
	}

	var files []FileCompletion
	for _, entry := range entries {
		// Skip hidden files unless query starts with .
		if strings.HasPrefix(entry.Name(), ".") && !strings.HasPrefix(query, ".") {
			continue
		}

		relPath := filepath.Join(dir, entry.Name())
		if dir == "." {
			relPath = entry.Name()
		}

		files = append(files, FileCompletion{
			Path:    filepath.Join(absDir, entry.Name()),
			Name:    entry.Name(),
			IsDir:   entry.IsDir(),
			RelPath: relPath,
		})
	}

	// Filter by query if provided
	if query != "" {
		source := FileCompletionSource(files)
		matches := fuzzy.FindFrom(query, source)

		var filtered []FileCompletion
		for _, match := range matches {
			filtered = append(filtered, files[match.Index])
		}

		// Also include prefix matches
		queryLower := strings.ToLower(query)
		for _, f := range files {
			if strings.HasPrefix(strings.ToLower(f.Name), queryLower) {
				// Check if already included
				found := false
				for _, existing := range filtered {
					if existing.Path == f.Path {
						found = true
						break
					}
				}
				if !found {
					filtered = append(filtered, f)
				}
			}
		}

		return filtered
	}

	return files
}

// ExpandGlob expands a glob pattern to matching files
func ExpandGlob(pattern string) ([]string, error) {
	originalPattern := pattern
	var err error
	pattern, err = ExpandUserPath(pattern)
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid glob pattern: %w", err)
	}

	if len(matches) == 0 {
		// Try as a literal path
		if _, err := os.Stat(pattern); err == nil {
			return []string{pattern}, nil
		}
		return nil, fmt.Errorf("no files match pattern: %s", originalPattern)
	}

	// Filter out directories
	var files []string
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			files = append(files, match)
		}
	}

	// Sort for deterministic ordering across filesystems
	sort.Strings(files)

	return files, nil
}

// FormatFileSize returns a human-readable file size
func FormatFileSize(bytes int64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)

	switch {
	case bytes >= GB:
		return fmt.Sprintf("%.1fGB", float64(bytes)/GB)
	case bytes >= MB:
		return fmt.Sprintf("%.1fMB", float64(bytes)/MB)
	case bytes >= KB:
		return fmt.Sprintf("%.1fKB", float64(bytes)/KB)
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

// attachFile attempts to attach a file, prompting for directory approval if needed
func (m *Model) attachFile(path string) (tea.Model, tea.Cmd) {
	var err error
	path, err = ExpandUserPath(path)
	if err != nil {
		return m.showSystemMessage(fmt.Sprintf("Failed to expand path: %v", err))
	}
	// Check if the path is approved
	if !m.approvedDirs.IsPathApproved(path) {
		// Need approval - show dialog
		options := GetParentOptions(path)
		m.pendingFilePath = path
		m.dialog.ShowDirApproval(path, options)
		return m, nil
	}

	// Path is approved, attach the file
	attachment, err := AttachFile(path)
	if err != nil {
		return m.showSystemMessage(fmt.Sprintf("Failed to attach file: %v", err))
	}

	// Check if already attached
	for _, f := range m.files {
		if f.Path == attachment.Path {
			return m.showSystemMessage(fmt.Sprintf("File already attached: %s", attachment.Name))
		}
	}

	m.files = append(m.files, *attachment)
	return m.showFooterSuccess(fmt.Sprintf("Attached %s (%s).", attachment.Name, FormatFileSize(attachment.Size)))
}

// attachFiles attaches multiple files from a glob pattern
func (m *Model) attachFiles(pattern string) (tea.Model, tea.Cmd) {
	// Expand the glob pattern
	paths, err := ExpandGlob(pattern)
	if err != nil {
		return m.showSystemMessage(fmt.Sprintf("Failed to expand pattern: %v", err))
	}

	if len(paths) == 0 {
		return m.showSystemMessage(fmt.Sprintf("No files match pattern: %s", pattern))
	}

	// For multiple files, check approval first
	for _, path := range paths {
		if !m.approvedDirs.IsPathApproved(path) {
			// Need approval for this path - show dialog for first unapproved
			options := GetParentOptions(path)
			m.pendingFilePath = path
			m.dialog.ShowDirApproval(path, options)
			return m, nil
		}
	}

	// All paths approved, attach them
	var attached []string
	var totalSize int64
	for _, path := range paths {
		attachment, err := AttachFile(path)
		if err != nil {
			continue // Skip files that can't be read
		}

		// Check if already attached
		alreadyAttached := false
		for _, f := range m.files {
			if f.Path == attachment.Path {
				alreadyAttached = true
				break
			}
		}
		if !alreadyAttached {
			m.files = append(m.files, *attachment)
			attached = append(attached, attachment.Name)
			totalSize += attachment.Size
		}
	}

	if len(attached) == 0 {
		return m.showFooterMuted("No new files attached.")
	}

	if len(attached) == 1 {
		return m.showFooterSuccess(fmt.Sprintf("Attached %s (%s).", attached[0], FormatFileSize(totalSize)))
	}
	return m.showSystemMessage(fmt.Sprintf("Attached %d files (%s):\n- %s",
		len(attached), FormatFileSize(totalSize), strings.Join(attached, "\n- ")))
}

// clearFiles removes all attached files
func (m *Model) clearFiles() {
	m.files = nil
}
