package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/secrettext"
)

// InspectorDefinition describes configured work, not a runnable or editable
// copy. Only this projection crosses the scheduler boundary. In particular,
// don't embed ProgramConfig, LLMConfig, labels, or arbitrary JSON here.
type InspectorDefinition struct {
	ID                string            `json:"id"`
	RunnerType        RunnerType        `json:"runner_type"`
	Program           *InspectorProgram `json:"program,omitempty"`
	LLM               *InspectorLLM     `json:"llm,omitempty"`
	TimeoutSeconds    int               `json:"timeout_seconds"`
	ConcurrencyPolicy string            `json:"concurrency_policy"`
	MaxConcurrentRuns int               `json:"max_concurrent_runs"`
	MisfirePolicy     string            `json:"misfire_policy"`
	RetryPolicy       RetryPolicy       `json:"retry_policy"`
	Redacted          bool              `json:"redacted"`
	Truncated         bool              `json:"truncated"`
}

type InspectorProgram struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	Cwd     string   `json:"cwd,omitempty"`
	Shell   bool     `json:"shell"`
}

type InspectorLLM struct {
	AgentName    string `json:"agent_name"`
	Instructions string `json:"instructions"`
	Cwd          string `json:"cwd"`
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	MaxTurns     int    `json:"max_turns,omitempty"`
	Tools        string `json:"tools,omitempty"`
	Skills       string `json:"skills,omitempty"`
	Progressive  bool   `json:"progressive,omitempty"`
	StopWhen     string `json:"stop_when,omitempty"`
	ContinueWith string `json:"continue_with,omitempty"`
}

var errInvalidDefinition = errors.New("invalid or oversized job definition")

// Read exactly one job, without loading history, labels or unbounded configs.
func (m *Manager) definition(ctx context.Context, id string) (InspectorDefinition, error) {
	var d InspectorDefinition
	var runner, retry []byte
	err := m.db.QueryRowContext(ctx, `SELECT id,runner_type,
  CASE WHEN length(CAST(runner_config AS BLOB)) <= 2097152 THEN runner_config END,
  timeout_seconds,concurrency_policy,max_concurrent_runs,misfire_policy,
  substr(CAST(retry_policy AS BLOB),1,65537) FROM jobs_v2 WHERE id=?`, id).Scan(
		&d.ID, &d.RunnerType, &runner, &d.TimeoutSeconds, &d.ConcurrencyPolicy, &d.MaxConcurrentRuns, &d.MisfirePolicy, &retry)
	if err != nil {
		return InspectorDefinition{}, recordReadError(err)
	}
	if len(runner) == 0 || len(retry) > inspectorOutputBytes {
		return InspectorDefinition{}, errInvalidDefinition
	}
	d.RetryPolicy = decodeRetryPolicy(retry)
	// Decode into the same narrow types sent over the wire, ignoring even future
	// runner options unless explicitly reviewed for display.
	switch d.RunnerType {
	case RunnerProgram:
		err = json.Unmarshal(runner, &d.Program)
	case RunnerLLM:
		err = json.Unmarshal(runner, &d.LLM)
	default:
		return InspectorDefinition{}, errInvalidDefinition
	}
	if err != nil {
		return InspectorDefinition{}, errInvalidDefinition
	}
	return d.preview(id)
}

// argv values are separate strings. A credential flag can name the next
// element, so running a text redactor on each string alone is insufficient.
const credentialOption = `--[\w-]*(?:token|secret|pass(?:word|wd)?|pwd|auth|(?:api|private|access|secret)[-_]?key|credentials?|cookie|authorization|user|header|oauth2-bearer)`
const credentialName = `(?:\w+_(?:token|secret|pwd|auth|key)|\w*password)`

var secretFlag = regexp.MustCompile(`^(?:-[ubH]|(?i:` + credentialOption + `|` + credentialName + `))$`)
var attachedSecret = regexp.MustCompile(`^-[ubH].`)

// Supplement the shared detectors for generic token flags and assignments in
// free text. Keep the surrounding task description visible.
var definitionSecrets = func() *secrettext.Redactor {
	redactor, err := secrettext.New(nil, []string{
		`(?:^|\s)(?:"-[ubH][^"\n]+"|'-[ubH][^'\n]+'|-[ubH](?:"[^"\n]*"|'[^'\n]*'|[^\s]+))`,
		`(?i)(?:` + credentialOption + `(?:=|\s+)|\b(?:` + credentialName + `|token|secret)\s*[:=]\s*)(?:"[^"\n]*"|'[^'\n]*'|[^\s]+)`,
	})
	if err != nil {
		panic(err)
	}
	return redactor
}()

// Apply the same limits and redaction to both local and remote records. This is
// defense in depth, not a guarantee that arbitrary free text is safe to share.
func (d InspectorDefinition) preview(id string) (InspectorDefinition, error) {
	if d.ID != id || !ValidReadID(id) {
		return InspectorDefinition{}, errInvalidDefinition
	}
	text := func(value string, limit int) string {
		safe, hits := definitionSecrets.Redact(value)
		d.Redacted = d.Redacted || len(hits) > 0
		clipped, short := inspectorText(safe, limit)
		d.Truncated = d.Truncated || short
		return clipped
	}
	meta := func(fields ...*string) {
		for _, p := range fields {
			*p = text(*p, 1024)
		}
	}
	meta(&d.ConcurrencyPolicy, &d.MisfirePolicy, &d.RetryPolicy.Backoff, &d.RetryPolicy.InitialDelay, &d.RetryPolicy.MaxDelay)
	switch {
	case d.RunnerType == RunnerProgram && d.Program != nil && d.LLM == nil && d.Program.Command != "":
		p := d.Program
		meta(&p.Cwd)
		p.Command = text(p.Command, inspectorOutputBytes)
		hidden := false
		remaining := inspectorOutputBytes
		for i, arg := range p.Args {
			if i >= 256 || remaining == 0 {
				d.Truncated = true
				p.Args = p.Args[:i]
				break
			}
			flag, _, inline := strings.Cut(arg, "=")
			sensitive := secretFlag.MatchString(flag)
			if hidden || sensitive && inline || attachedSecret.MatchString(arg) {
				d.Redacted = true
				p.Args[i] = "[redacted]"
			} else {
				p.Args[i] = text(arg, remaining)
			}
			hidden = sensitive && !inline
			remaining = max(0, remaining-len(p.Args[i]))
		}
	case d.RunnerType == RunnerLLM && d.LLM != nil && d.Program == nil && d.LLM.Instructions != "":
		l := d.LLM
		meta(&l.AgentName, &l.Cwd, &l.Provider, &l.Model, &l.Tools, &l.Skills, &l.StopWhen)
		l.Instructions = text(l.Instructions, inspectorOutputBytes)
		l.ContinueWith = text(l.ContinueWith, inspectorOutputBytes)
	default:
		return InspectorDefinition{}, errInvalidDefinition
	}
	return d, nil
}

func (s *Reader) inspectDefinition(ctx context.Context, id string) (InspectorDefinition, error) {
	if s.Local() {
		return s.local.definition(ctx, id)
	}
	// Existing remote read grants cover summaries and output, not instructions.
	if os.Getenv("TERM_LLM_JOBS_DEFINITIONS") != "1" {
		return InspectorDefinition{}, errDefinitionsDisabled
	}
	var d InspectorDefinition
	if err := s.getJSON(ctx, "/v2/jobs/"+id+"/definition", inspectorRunBudget, &d); err != nil {
		return InspectorDefinition{}, recordReadError(err)
	}
	return d.preview(id)
}

var errDefinitionsDisabled = errors.New("remote job definitions are not enabled")

func (s *HTTP) serveDefinition(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "private, no-store")
	if _, linked := linkeddevices.DeviceFromRequest(r); linked {
		wire.WriteOpenAIError(w, http.StatusForbidden, "permission_error", "jobs require owner access")
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request", "expected GET")
		return
	}
	if !ValidReadID(id) {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request", "expected a valid job ID")
		return
	}
	item, err := s.jobsV2.definition(r.Context(), id)
	writeInspectorRecord(w, "job", item, err)
}
