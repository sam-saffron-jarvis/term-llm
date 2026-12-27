package core

import (
	"context"
	"strings"
)

// SpillRecoveryMode controls how an automatic overflow receipt names saved files.
type SpillRecoveryMode uint8

const (
	SpillRecoveryNone SpillRecoveryMode = iota
	SpillRecoveryURI
	SpillRecoveryURIAndShell
	SpillRecoveryShellPath
)

// AutoSpillPolicy is attached by the engine only for eligible direct calls to
// local shell and read_url when a permitted recovery route is available.
type AutoSpillPolicy struct {
	PreviewLimit int
	Recovery     SpillRecoveryMode
	SaveText     func(ctx context.Context, ext, content string, recovery SpillRecoveryMode) string
}

type autoSpillPolicyKey struct{}

// ContextWithAutoSpillPolicy attaches an engine-decided auto-spill policy to ctx.
func ContextWithAutoSpillPolicy(ctx context.Context, policy AutoSpillPolicy) context.Context {
	return context.WithValue(ctx, autoSpillPolicyKey{}, policy)
}

// AutoSpillPolicyFromContext returns the auto-spill policy for the current direct tool call.
func AutoSpillPolicyFromContext(ctx context.Context) (AutoSpillPolicy, bool) {
	if ctx == nil {
		return AutoSpillPolicy{}, false
	}
	policy, ok := ctx.Value(autoSpillPolicyKey{}).(AutoSpillPolicy)
	return policy, ok
}

// SessionScratchDisabler is implemented by providers that manage their own
// spill transport (such as agy-bin) and must not receive session scratch integration.
type SessionScratchDisabler interface {
	DisablesSessionScratch() bool
}

// ProviderDisablesSessionScratch reports whether p opts out of session scratch integration.
func ProviderDisablesSessionScratch(p Provider) bool {
	if p == nil {
		return false
	}
	if disabler, ok := p.(SessionScratchDisabler); ok {
		return disabler.DisablesSessionScratch()
	}
	return false
}

// AppendSpillNotice appends a separately carried saved/not-saved notice after
// preview truncation so the reference is never clipped.
func AppendSpillNotice(output ToolOutput) ToolOutput {
	notice := strings.TrimSpace(output.SpillNotice)
	output.SpillNotice = ""
	if notice == "" {
		return output
	}
	output.Content = appendNoticeText(output.Content, notice)
	if len(output.ContentParts) > 0 {
		parts := CloneToolContentParts(output.ContentParts)
		appended := false
		for i := len(parts) - 1; i >= 0; i-- {
			if parts[i].Type == ToolContentPartText {
				parts[i].Text = appendNoticeText(parts[i].Text, notice)
				appended = true
				break
			}
		}
		if !appended {
			parts = append(parts, ToolContentPart{Type: ToolContentPartText, Text: notice})
		}
		output.ContentParts = parts
	}
	return output
}

func appendNoticeText(body, notice string) string {
	if body == "" {
		return notice
	}
	if strings.HasSuffix(body, "\n") {
		return body + notice
	}
	return body + "\n" + notice
}
