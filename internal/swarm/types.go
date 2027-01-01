// Package swarm runs a collection of existing agents with per-member prompts
// and shared coordination tools scoped to a single invocation.
package swarm

import (
	"context"
	"encoding/json"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// Options contains command inputs, not the properties of any particular agent.
type Options struct {
	Agent, Model, Prompt, File   string
	ReadDirs, WriteDirs          []string // Caller-supplied permissions, never set by the JS manifest.
	Count, Concurrency, MaxTurns int
	Tools                        []string // nil selects the board and manifest tools; non-nil selects exactly these
	JSON                         bool
}

type Assignment struct {
	Name   string `json:"name,omitempty"`
	Agent  string `json:"agent"`
	Model  string `json:"model,omitempty"`
	Prompt string `json:"prompt"`
	Count  int    `json:"count,omitempty"`
}

type Member struct {
	ID     string `json:"id"`
	Agent  string `json:"agent"`
	Model  string `json:"model,omitempty"`
	Prompt string `json:"prompt"`
	Inbox  *Inbox `json:"-"` // Set per run; nil when the CLI disables posting.
}

type Definition struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type Plan struct {
	Members []Member
	Tools   []Definition
	Source  string
}

type Result struct {
	AgentID       string `json:"agent_id,omitempty"`
	Handle        string `json:"handle,omitempty"`
	Status        string `json:"status,omitempty"`
	ResultPending bool   `json:"result_pending,omitempty"`
	ID            string `json:"id"`
	Agent         string `json:"agent"`
	Model         string `json:"model,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Output        string `json:"output,omitempty"`
	Error         string `json:"error,omitempty"`
}

type Post struct {
	ID      int      `json:"id"`
	From    string   `json:"from"`
	To      []string `json:"to,omitempty"` // Set only on parent posts.
	Message string   `json:"message"`
}

type Page struct {
	Posts []Post `json:"posts"`
	More  bool   `json:"more"`
}

type Worker func(context.Context, Member, string, []core.Tool) Result

type Env struct {
	Board *Board
	JS    *JSTools
}

type manifest struct {
	Agents []Assignment `json:"agents"`
	Tools  []Definition `json:"tools"`
}

// Keep the cell interface private to the JavaScript bridge.
type cellResult struct {
	Value json.RawMessage
	State json.RawMessage
}
