package sidequestion

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// BuildMessages constructs a bounded provider request. It preserves the exact
// main-session prefix whenever possible for prompt-cache reuse, then drops old
// side history before trimming main history at complete user-turn boundaries.
func BuildMessages(snapshot []core.Message, history []Entry, question, providerName, model string, runtimeInputLimit int) ([]core.Message, error) {
	return BuildMessagesWithByteBudget(snapshot, history, question, providerName, model, runtimeInputLimit, 0)
}

// BuildMessagesWithByteBudget is like BuildMessages and additionally enforces a
// serialized prompt byte cap (when maxPromptBytes > 0) for tool-free providers
// that reject oversized flattened prompts instead of spilling them.
func BuildMessagesWithByteBudget(snapshot []core.Message, history []Entry, question, providerName, model string, runtimeInputLimit, maxPromptBytes int) ([]core.Message, error) {
	budget := replayBudget(providerName, model, runtimeInputLimit, maxPromptBytes)
	return buildMessagesWithinSideBudget(snapshot, history, question, budget)
}

func buildMessagesWithinBudget(snapshot []core.Message, history []Entry, question string, budget int) ([]core.Message, error) {
	return buildMessagesWithinSideBudget(snapshot, history, question, sideBudget{tokens: budget})
}

func TestSystemPolicyRequestsUsefulMarkdownWithoutForcedVerbosity(t *testing.T) {
	for _, want := range []string{
		"clear Markdown structure",
		"headings, bullets, tables, or code blocks",
		"enough detail",
		"simple question",
		"one response",
		"no tools",
		"cannot inspect files, run commands, search, delegate, or take actions",
	} {
		if !strings.Contains(SystemPolicy, want) {
			t.Fatalf("SystemPolicy missing %q:\n%s", want, SystemPolicy)
		}
	}
}

func TestPrepareContextSnapshotRemovesDanglingToolsAndPreservesAnchors(t *testing.T) {
	messages := []core.Message{
		{Role: core.RoleUser, CacheAnchor: true, Parts: []core.Part{{Type: core.PartText, Text: "completed"}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "complete", Name: "read"}}}},
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "complete"}}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "partial"}, {Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "dangling", Name: "write"}}, {Type: core.PartProviderReplay}}},
		{Role: core.RoleEvent, Parts: []core.Part{{Type: core.PartText, Text: "ui only"}}},
	}
	got := PrepareContextSnapshot(messages)
	if len(got) != 4 {
		t.Fatalf("snapshot len = %d, want 4: %#v", len(got), got)
	}
	if !got[0].CacheAnchor {
		t.Fatal("cache anchor was not retained")
	}
	last := got[len(got)-1]
	if len(last.Parts) != 1 || last.Parts[0].Text != "partial" {
		t.Fatalf("dangling protocol was retained: %#v", last.Parts)
	}
	if !messages[0].CacheAnchor || len(messages[3].Parts) != 3 {
		t.Fatal("snapshot mutated source")
	}
}

func TestCloneMessagesDeepCopiesMutablePartMetadata(t *testing.T) {
	messages := []core.Message{{Role: core.RoleAssistant, Parts: []core.Part{{
		Type:                  core.PartProviderReplay,
		ReasoningSummaryParts: []string{"summary"},
		ProviderReplay:        &core.ProviderReplayItem{Raw: []byte(`{"id":"one"}`)},
		ToolCall:              &core.ToolCall{ID: "call", Arguments: []byte(`{"value":1}`), ThoughtSig: []byte("sig")},
		ToolResult: &core.ToolResult{ID: "call", ContentParts: []core.ToolContentPart{{
			Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{Base64: "image"},
		}}, Images: []string{"path"}, ThoughtSig: []byte("result-sig")},
	}}}}
	cloned := CloneMessages(messages)
	cloned[0].Parts[0].ReasoningSummaryParts[0] = "changed"
	cloned[0].Parts[0].ProviderReplay.Raw[0] = 'x'
	cloned[0].Parts[0].ToolCall.Arguments[0] = 'x'
	cloned[0].Parts[0].ToolCall.ThoughtSig[0] = 'x'
	cloned[0].Parts[0].ToolResult.ContentParts[0].ImageData.Base64 = "changed"
	cloned[0].Parts[0].ToolResult.Images[0] = "changed"
	cloned[0].Parts[0].ToolResult.ThoughtSig[0] = 'x'

	part := messages[0].Parts[0]
	if part.ReasoningSummaryParts[0] != "summary" || part.ProviderReplay.Raw[0] == 'x' || part.ToolCall.Arguments[0] == 'x' ||
		part.ToolCall.ThoughtSig[0] == 'x' || part.ToolResult.ContentParts[0].ImageData.Base64 != "image" ||
		part.ToolResult.Images[0] != "path" || part.ToolResult.ThoughtSig[0] == 'x' {
		t.Fatalf("clone mutated source metadata: %#v", part)
	}
}

func TestBuildMessagesRefreshesMainAndKeepsChronologicalHistory(t *testing.T) {
	got, err := buildMessagesWithinBudget([]core.Message{core.UserText("new main fact")}, []Entry{
		{Question: "q1", Response: "a1"},
		{Question: "q2", Response: "a2"},
	}, "q3", 10_000)
	must.NoErr(t, err)
	var texts []string
	for _, msg := range got {
		for _, part := range msg.Parts {
			if part.Type == core.PartText {
				texts = append(texts, part.Text)
			}
		}
	}
	joined := strings.Join(texts, "|")
	for _, want := range []string{"new main fact", SystemPolicy, "q1", "a1", "q2", "a2", "q3"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("messages %q missing %q", joined, want)
		}
	}
}

func TestBuildMessagesPreservesMainPrefixBeforeSidePolicy(t *testing.T) {
	got, err := buildMessagesWithinBudget([]core.Message{
		core.SystemText("system"),
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "platform"}}},
		core.UserText("main question"),
		core.AssistantText("main answer"),
	}, []Entry{{Question: "side one", Response: "side answer"}}, "side two", 10_000)
	must.NoErr(t, err)
	wantRoles := []core.Role{core.RoleSystem, core.RoleDeveloper, core.RoleUser, core.RoleAssistant, core.RoleUser, core.RoleAssistant, core.RoleDeveloper, core.RoleUser}
	wantTexts := []string{"system", "platform", "main question", "main answer", "side one", "side answer", SystemPolicy, "side two"}
	if len(got) != len(wantRoles) {
		t.Fatalf("messages = %#v", got)
	}
	for i := range got {
		if got[i].Role != wantRoles[i] || len(got[i].Parts) != 1 || got[i].Parts[0].Text != wantTexts[i] {
			t.Fatalf("message %d = %#v, want role=%s text=%q", i, got[i], wantRoles[i], wantTexts[i])
		}
	}
}

func TestBuildMessagesUsesRuntimeInputLimit(t *testing.T) {
	got, err := BuildMessages([]core.Message{core.UserText(strings.Repeat("main ", 2000))}, nil, "side", "unknown", "unknown", 1_000)
	must.NoErr(t, err)
	if tokens := estimateSideMessageTokens(got); tokens > 800 {
		t.Fatalf("tokens = %d, want runtime-derived budget <= 800", tokens)
	}
}

func TestBuildMessagesKeepsLargeSelfManagedProviderSnapshot(t *testing.T) {
	// claude-bin publishes no input limit and Engine.InputLimit() is zero for it,
	// so a realistic transcript used to collapse into the unknown-model fallback
	// and leave only the policy plus the question.
	snapshot := []core.Message{core.SystemText("system prompt")}
	for i := range 40 {
		snapshot = append(snapshot,
			core.UserText(fmt.Sprintf("main question %d %s", i, strings.Repeat("detail ", 200))),
			core.AssistantText(fmt.Sprintf("main answer %d %s", i, strings.Repeat("reply ", 200))))
	}
	for _, model := range []string{"opus-max", "fable-medium", "sonnet"} {
		t.Run(model, func(t *testing.T) {
			got, err := BuildMessages(snapshot, nil, "what changed?", "claude-bin", model, 0)
			must.NoErr(t, err)
			if len(got) != len(snapshot)+2 {
				t.Fatalf("messages = %d, want the whole %d-message snapshot plus policy and question", len(got), len(snapshot))
			}
			if !strings.Contains(messageText(got), "main question 0") {
				t.Fatal("oldest main turn was trimmed away")
			}
		})
	}
}

func TestBuildMessagesStillTrimsBeyondSelfManagedHelperBudget(t *testing.T) {
	limit := llm.HelperInputLimitForProviderModel("claude-bin", "opus-max")
	if limit <= 0 {
		t.Fatalf("helper input limit = %d, want a positive claude-bin assumption", limit)
	}
	snapshot := []core.Message{core.SystemText("system prompt")}
	for i := range 400 {
		snapshot = append(snapshot,
			core.UserText(fmt.Sprintf("main question %d %s", i, strings.Repeat("detail ", 400))),
			core.AssistantText(fmt.Sprintf("main answer %d %s", i, strings.Repeat("reply ", 400))))
	}
	got, err := BuildMessages(snapshot, nil, "what changed?", "claude-bin", "opus-max", 0)
	must.NoErr(t, err)
	if tokens := estimateSideMessageTokens(got); tokens > int(float64(limit)*sideInputBudgetRatio) {
		t.Fatalf("tokens = %d, want within the %d-token claude-bin helper budget", tokens, limit)
	}
	if len(got) >= len(snapshot) {
		t.Fatalf("messages = %d, want an oversized snapshot to still be trimmed", len(got))
	}
}

func TestBuildMessagesDropsOldSideHistoryBeforeMainPrefix(t *testing.T) {
	snapshot := []core.Message{core.SystemText("system"), core.UserText("main question"), core.AssistantText("main answer")}
	history := []Entry{
		{Question: strings.Repeat("old question ", 30), Response: strings.Repeat("old answer ", 30)},
		{Question: "recent side question", Response: "recent side answer"},
	}
	required := []core.Message{
		core.UserText(history[1].Question), core.AssistantText(history[1].Response),
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: SystemPolicy}}},
		core.UserText("current question"),
	}
	budget := estimateSideMessageTokens(append(CloneMessages(snapshot), required...))
	got, err := buildMessagesWithinBudget(snapshot, history, "current question", budget)
	must.NoErr(t, err)
	if len(got) < len(snapshot) || !reflect.DeepEqual(got[:len(snapshot)], snapshot) {
		t.Fatalf("main cache prefix changed: %#v", got)
	}
	joined := messageText(got)
	if strings.Contains(joined, "old question") || !strings.Contains(joined, "recent side question") {
		t.Fatalf("wrong side history retained: %q", joined)
	}
	if tokens := estimateSideMessageTokens(got); tokens > budget {
		t.Fatalf("tokens = %d, budget = %d", tokens, budget)
	}
}

func TestBuildMessagesTrimsMainAtCompleteUserTurnBoundary(t *testing.T) {
	call := &core.ToolCall{ID: "read-1", Name: "read"}
	result := &core.ToolResult{ID: "read-1", Name: "read", Content: "result"}
	snapshot := []core.Message{
		core.SystemText("system"),
		core.UserText(strings.Repeat("old turn ", 80)),
		core.AssistantText(strings.Repeat("old response ", 80)),
		core.UserText("recent turn"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: call}}},
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: result}}},
		core.AssistantText("recent answer"),
	}
	required := []core.Message{
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: SystemPolicy}}},
		core.UserText("why?"),
	}
	budget := estimateSideMessageTokens(append(append([]core.Message{snapshot[0]}, snapshot[3:]...), required...))
	got, err := buildMessagesWithinBudget(snapshot, nil, "why?", budget)
	must.NoErr(t, err)
	joined := messageText(got)
	if strings.Contains(joined, "old turn") || !strings.Contains(joined, "recent turn") {
		t.Fatalf("wrong main turn retained: %q", joined)
	}
	if len(got) < 6 || got[0].Role != core.RoleSystem || got[1].Role != core.RoleUser {
		t.Fatalf("invalid retained boundary: %#v", got)
	}
	var calls, results int
	for _, msg := range got {
		for _, part := range msg.Parts {
			if part.ToolCall != nil {
				calls++
			}
			if part.ToolResult != nil {
				results++
			}
		}
	}
	if calls != 1 || results != 1 {
		t.Fatalf("tool cycle split: calls=%d results=%d messages=%#v", calls, results, got)
	}
	if tokens := estimateSideMessageTokens(got); tokens > budget {
		t.Fatalf("tokens = %d, budget = %d", tokens, budget)
	}
}

func TestBuildMessagesPreservesCompactionAnchorWhenItFits(t *testing.T) {
	anchor := core.Message{Role: core.RoleUser, CacheAnchor: true, Parts: []core.Part{{Type: core.PartText, Text: "compaction summary"}}}
	snapshot := []core.Message{
		core.SystemText("system"), anchor, core.AssistantText("summary acknowledged"),
		core.UserText(strings.Repeat("old ", 100)), core.AssistantText(strings.Repeat("answer ", 100)),
		core.UserText("recent"), core.AssistantText("current"),
	}
	required := []core.Message{
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: SystemPolicy}}}, core.UserText("side"),
	}
	budget := estimateSideMessageTokens(append(append(CloneMessages(snapshot[:3]), snapshot[5:]...), required...))
	got, err := buildMessagesWithinBudget(snapshot, nil, "side", budget)
	must.NoErr(t, err)
	if len(got) < 5 || !got[1].CacheAnchor || got[1].Parts[0].Text != "compaction summary" {
		t.Fatalf("compaction anchor lost: %#v", got)
	}
}

func TestBuildMessagesTruncatesOversizedQuestionToBudget(t *testing.T) {
	budget := estimateSideMessageTokens([]core.Message{
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: SystemPolicy}}},
		core.UserText(""),
	}) + 20
	got, err := buildMessagesWithinBudget(nil, nil, strings.Repeat("question ", 200), budget)
	must.NoErr(t, err)
	if tokens := estimateSideMessageTokens(got); tokens > budget {
		t.Fatalf("tokens = %d, budget = %d", tokens, budget)
	}
	if len(got) != 2 || got[1].Role != core.RoleUser || strings.TrimSpace(got[1].Parts[0].Text) == "" {
		t.Fatalf("required question missing: %#v", got)
	}
}

func messageText(messages []core.Message) string {
	var texts []string
	for _, msg := range messages {
		for _, part := range msg.Parts {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "|")
}

func TestBuildMessagesResanitizesSteeredToolCycleAfterTrim(t *testing.T) {
	call := &core.ToolCall{ID: "call-1", Name: "read"}
	result := &core.ToolResult{ID: "call-1", Name: "read", Content: "tool result"}
	snapshot := []core.Message{
		core.UserText(strings.Repeat("large old turn ", 100)),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: call}}},
		core.UserText("steering"),
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: result}}},
		core.AssistantText("answer after tool"),
	}
	required := []core.Message{
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: SystemPolicy}}},
		core.UserText("side question"),
	}
	budget := estimateSideMessageTokens(append([]core.Message{snapshot[2], snapshot[4]}, required...))
	got, err := buildMessagesWithinBudget(snapshot, nil, "side question", budget)
	must.NoErr(t, err)
	for _, msg := range got {
		for _, part := range msg.Parts {
			if part.ToolResult != nil {
				t.Fatalf("trim retained orphaned tool result: %#v", got)
			}
		}
	}
}

func TestBuildMessagesTruncatesOversizedRecentTurnBeforeDroppingIt(t *testing.T) {
	snapshot := []core.Message{
		core.UserText("inspect the output"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call-1", Name: "read"}}}},
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "call-1", Name: "read", Content: strings.Repeat("large result ", 500)}}}},
		core.AssistantText("the useful conclusion"),
	}
	budget := estimateSideMessageTokens([]core.Message{
		core.UserText("inspect the output"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: snapshot[1].Parts[0].ToolCall}}},
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "call-1", Name: "read", Content: "short"}}}},
		core.AssistantText("the useful conclusion"),
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: SystemPolicy}}},
		core.UserText("what matters?"),
	}) + 20
	got, err := buildMessagesWithinBudget(snapshot, nil, "what matters?", budget)
	must.NoErr(t, err)
	joined := messageText(got)
	if !strings.Contains(joined, "inspect the output") || !strings.Contains(joined, "the useful conclusion") {
		t.Fatalf("oversized recent turn was discarded instead of truncated: %q", joined)
	}
	if tokens := estimateSideMessageTokens(got); tokens > budget {
		t.Fatalf("tokens = %d, budget = %d", tokens, budget)
	}
}

func TestTruncateTextToTokensPreservesValidUTF8(t *testing.T) {
	got := truncateTextToTokens("日本語の質問です", 2)
	if !utf8.ValidString(got) || got == "" {
		t.Fatalf("truncated text = %q, want non-empty valid UTF-8", got)
	}
}

func TestPrepareContextSnapshotRejectsMalformedToolOrdering(t *testing.T) {
	messages := []core.Message{
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "same"}}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "same", Name: "read"}}}},
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "same"}}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "same", Name: "duplicate"}}}},
	}
	got := PrepareContextSnapshot(messages)
	if len(got) != 2 || got[0].Parts[0].ToolCall == nil || got[1].Parts[0].ToolResult == nil {
		t.Fatalf("malformed ordering was globally matched: %#v", got)
	}
}

func TestAppendHistoryCapsAtTwenty(t *testing.T) {
	var history []Entry
	for i := 0; i < 25; i++ {
		history = AppendHistory(history, Entry{Question: string(rune('a' + i)), Response: "ok"})
	}
	if len(history) != HistoryLimit || history[0].Question != "f" {
		t.Fatalf("history = len %d first %q", len(history), history[0].Question)
	}
}

func TestRunDisablesCapabilitiesAndRejectsToolCall(t *testing.T) {
	provider := mockprovider.NewMockProvider("mock").AddToolCall("call-1", "danger", map[string]any{"path": "/tmp/x"})
	result, err := runRequest(context.Background(), provider, core.Request{
		Search:   true,
		Tools:    []core.ToolSpec{{Name: "danger"}},
		Messages: []core.Message{core.UserText("do it")},
	}, true, nil)
	must.NoErr(t, err)
	if !result.Synthetic || result.Response != ToolAttemptResponse {
		t.Fatalf("result = %#v", result)
	}
	if len(provider.Requests) != 1 {
		t.Fatalf("requests = %d", len(provider.Requests))
	}
	req := provider.Requests[0]
	if !req.Ephemeral || req.Search || len(req.Tools) != 0 || req.MaxTurns != 1 || req.SessionID != "" {
		t.Fatalf("unsafe request: %#v", req)
	}
	if req.Responses == nil || !req.Responses.MultiAgent.EnabledSet || req.Responses.MultiAgent.Enabled || !req.Responses.ProgrammaticToolCalling.EnabledSet || req.Responses.ProgrammaticToolCalling.Enabled {
		t.Fatalf("native controls not disabled: %#v", req.Responses)
	}
}

func TestBuildMessagesWithByteBudgetCapsOversizedToolReplay(t *testing.T) {
	snapshot := []core.Message{
		core.SystemText("system instructions"),
		core.UserText("early turn"),
		core.AssistantText("early answer"),
		core.UserText("recent turn"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "c1", Name: "read", Arguments: []byte(`{"path":"big.log"}`)}}}},
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "c1", Name: "read", Content: strings.Repeat("log line\n", 25_000)}}}},
		core.AssistantText("recent conclusion"),
	}
	const byteCap = 20_000
	got, err := BuildMessagesWithByteBudget(snapshot, nil, "summarize the recent conclusion", "agy-bin", "gemini-4-neon", 0, byteCap)
	must.NoErr(t, err)
	if bytes := estimateFlattenedPromptBytes(got); bytes > byteCap {
		t.Fatalf("flattened prompt bytes = %d, exceeds cap %d", bytes, byteCap)
	}
	joined := messageText(got)
	if !strings.Contains(joined, "summarize the recent conclusion") {
		t.Fatalf("question lost from byte-trimmed replay: %q", joined)
	}
}

func TestBuildMessagesWithByteBudgetPreservesRecentImageUnderByteCap(t *testing.T) {
	// Large base64 image (~200 KB -> ~50k tokens) with small text must NOT be
	// stripped when model token window is large and flattened text is < 150 KB.
	imageB64 := strings.Repeat("A", 200_000)
	snapshot := []core.Message{
		core.SystemText("system instructions"),
		{
			Role: core.RoleUser,
			Parts: []core.Part{
				{Type: core.PartText, Text: "inspect this screenshot"},
				{Type: core.PartImage, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: imageB64}},
			},
		},
		core.AssistantText("I see the button."),
	}
	got, err := BuildMessagesWithByteBudget(snapshot, nil, "what color was the button?", "agy-bin", "gemini-4-neon", 0, 150_000)
	must.NoErr(t, err)
	foundImage := false
	for _, msg := range got {
		for _, part := range msg.Parts {
			if part.ImageData != nil && part.ImageData.Base64 == imageB64 {
				foundImage = true
			}
		}
	}
	if !foundImage {
		t.Fatal("recent image was stripped even though flattened text fit under 150 KB byte cap")
	}
}

func TestBuildMessagesWithByteBudgetTruncatesOversizedToolCallArguments(t *testing.T) {
	snapshot := []core.Message{
		core.SystemText("system"),
		core.UserText("write the huge file"),
		{Role: core.RoleAssistant, Parts: []core.Part{{
			Type: core.PartToolCall,
			ToolCall: &core.ToolCall{
				ID:         "call-1",
				Name:       "write_file",
				Arguments:  []byte(`{"path":"big.txt","content":"` + strings.Repeat("x", 200_000) + `"}`),
				ThoughtSig: []byte("OPAQUE_SIG"),
			},
		}}},
		{Role: core.RoleTool, Parts: []core.Part{{
			Type:       core.PartToolResult,
			ToolResult: &core.ToolResult{ID: "call-1", Name: "write_file", Content: "ok"},
		}}},
		core.AssistantText("wrote big.txt"),
	}
	const byteCap = 20_000
	got, err := BuildMessagesWithByteBudget(snapshot, nil, "what path did you write?", "agy-bin", "gemini-4-neon", 0, byteCap)
	must.NoErr(t, err)
	if bytes := estimateFlattenedPromptBytes(got); bytes > byteCap {
		t.Fatalf("flattened bytes = %d > %d", bytes, byteCap)
	}
	if !strings.Contains(messageText(got), "wrote big.txt") {
		t.Fatalf("recent assistant reply lost instead of truncating tool call args: %q", messageText(got))
	}
}

func sideFrameHistory(part core.ToolContentPart) []core.Message {
	return []core.Message{
		core.UserText("inspect the video"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "id", Name: "inspect_media", Arguments: json.RawMessage(`{}`)}}}},
		core.ToolResultMessageFromOutput("id", "inspect_media", core.ToolOutput{Content: "frame summary", ContentParts: []core.ToolContentPart{part}}, nil),
	}
}

// planTool stands in for tools that tell the model things nobody saves.
type planTool struct{ core.Tool }

func (planTool) Spec() core.ToolSpec { return core.ToolSpec{Name: "update_plan"} }
func (planTool) PrepareRequestContext(_ context.Context, req *core.Request) error {
	req.TurnContext.Plan = "The active plan."
	return nil
}

func TestForkPrefixMatchesMainConversation(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for _, tc := range []struct {
		name                             string
		strip, indirect, view, customRef bool
		plan                             bool
	}{
		{name: "inline"},
		{name: "stored", strip: true},
		{name: "indirect inline", indirect: true, view: true},
		{name: "indirect stored", strip: true, indirect: true, view: true},
		{name: "indirect stored custom upload path", strip: true, indirect: true, view: true, customRef: true},
		{name: "indirect without view_image", strip: true, indirect: true},
		{name: "unsaved plan", plan: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := &core.ToolImageData{MediaType: "image/png", Base64: strings.Repeat("YWJj", 8192)}
			part := core.ToolContentPart{Type: core.ToolContentPartImageData, ImageData: image, TimestampSeconds: 1.5}
			if tc.customRef {
				raw, err := base64.StdEncoding.DecodeString(image.Base64)
				must.NoErr(t, err)
				customPath := filepath.Join(os.Getenv("XDG_DATA_HOME"), "term-llm", "uploads", "custom-frame.png")
				must.NoErr(t, os.MkdirAll(filepath.Dir(customPath), 0o700))
				must.NoErr(t, os.WriteFile(customPath, raw, 0o600))
				part.ImagePath = customPath
			}
			history := sideFrameHistory(part)
			provider := mockprovider.NewMockProvider("main").AddTextResponse("done")
			main := engine.NewEngine(provider, nil)
			main.SetIndirectVision(tc.indirect)
			req := core.Request{Messages: history}
			if tc.view {
				req.Tools = []core.ToolSpec{{Name: "view_image"}}
			}
			if tc.plan {
				main.RegisterTool(planTool{})
				req.Tools = []core.ToolSpec{planTool{}.Spec()}
			}
			stream, err := main.Stream(t.Context(), req)
			must.NoErr(t, err)
			defer stream.Close()
			must.NoErr(t, must.ErrOf(core.CollectTextStream(stream, nil)))
			if n := len(provider.Requests); n != 1 {
				t.Fatalf("main requests = %d, want one", n)
			}
			if provider.Requests[0].ProviderConversation == nil {
				t.Fatal("no stable provider conversation")
			}
			if got := len(provider.Requests[0].Messages) - len(history); (got == 0) == (tc.view || tc.plan) {
				t.Fatalf("main request has %d unsaved messages", got)
			}
			prefix := provider.Requests[0].ProviderConversation.Messages
			want, err := json.Marshal(prefix)
			must.NoErr(t, err)

			stored, err := uploadstore.PartsJSONForStorage(history[2].Parts, tc.strip)
			must.NoErr(t, err)
			if got := strings.Contains(stored, `"image_path"`); got != tc.strip {
				t.Fatalf("stored image path = %v, want %v", got, tc.strip)
			}
			history[2].Parts = nil
			must.NoErr(t, json.Unmarshal([]byte(stored), &history[2].Parts))
			live := newForkableProvider("live")
			r := laneTurnRequest(live, mockprovider.NewMockProvider("replay"), "what changed?")
			r.Anchor.Messages = history
			r.Anchor.Provider.State = []byte(fmt.Sprintf(`{"session_id":"S1","messages_sent":%d,"transcript_digest":%q}`, len(prefix), testTranscriptDigest(prefix)))
			r.InputLimit = 4000 // The frame exceeds the replay budget, but has already been sent.
			r.IndirectVision = tc.indirect
			lane := &Lane{}
			defer lane.Close()
			turn, err := lane.PrepareTurn(r)
			must.NoErr(t, err)
			if turn.Mode() != TurnFork {
				t.Fatalf("mode = %v, want fork", turn.Mode())
			}
			if n := len(live.forkRequest); n != len(prefix)+2 {
				t.Fatalf("fork messages = %d, want prefix plus policy and question (%d)", n, len(prefix)+2)
			}
			got, err := json.Marshal(live.forkRequest[:len(prefix)])
			must.NoErr(t, err)
			if !bytes.Equal(got, want) {
				t.Fatalf("fork prefix differs from main provider JSON (%d bytes, want %d)", len(got), len(want))
			}
		})
	}
}

func TestStoredToolImageSideReplay(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	path := filepath.Join(home, "term-llm", "uploads", "frame.png")
	must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
	raw := []byte(strings.Repeat("video frame", 4096))
	must.NoErr(t, os.WriteFile(path, raw, 0o600))
	encoded := base64.StdEncoding.EncodeToString(raw)
	part := core.ToolContentPart{Type: core.ToolContentPartImageData, ImagePath: path, ImageData: &core.ToolImageData{Base64: "  "}}
	history := sideFrameHistory(part)
	checkReplay := func(t *testing.T, wire string, wantImage bool) {
		t.Helper()
		if strings.Contains(wire, "view_image") {
			t.Error("tool-free replay referenced view_image")
		}
		if strings.Contains(wire, home) {
			t.Error("side replay leaked the upload path")
		}
		if !strings.Contains(wire, "frame summary") {
			t.Error("side replay lost the frame summary")
		}
		if got := strings.Contains(wire, encoded); got != wantImage {
			t.Errorf("encoded frame present = %t, want %t", got, wantImage)
		}
	}
	for _, tc := range []struct {
		name                string
		limit               int
		indirect, wantImage bool
	}{
		{"native", 32000, false, true},
		{"compressed size does not set token cost", 4000, false, true},
		{"small token budget", 1500, false, false},
		{"indirect", 32000, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := mockprovider.NewMockProvider("mock").AddTextResponse("answer")
			lane := &Lane{}
			defer lane.Close()
			turn, err := lane.PrepareTurn(TurnRequest{
				Question: "what changed?", Anchor: Anchor{Messages: history}, InputLimit: tc.limit, IndirectVision: tc.indirect,
				NewProvider: func(string, string) (core.Provider, error) { return provider, nil },
			})
			must.NoErr(t, err)
			must.NoErr(t, must.ErrOf(turn.Run(t.Context(), nil)))
			if len(provider.Requests) != 1 {
				t.Fatalf("replay requests = %d, want one", len(provider.Requests))
			}
			req := provider.Requests[0]
			wire, err := json.Marshal(req.Messages)
			must.NoErr(t, err)
			if len(req.Tools) > 0 {
				t.Errorf("side replay has tools: %v", req.Tools)
			}
			checkReplay(t, string(wire), tc.wantImage)
		})
	}
	got, err := BuildMessagesWithByteBudget(history, nil, "question", "mock", "mock", 32000, 4096)
	must.NoErr(t, err)
	wire, err := json.Marshal(got)
	must.NoErr(t, err)
	checkReplay(t, string(wire), false)
	must.NoErr(t, os.Remove(path))
	// Missing uploads must not bypass fitting via zero-cost path placeholders.
	result := history[2].Parts[0].ToolResult
	result.ContentParts = make([]core.ToolContentPart, 128)
	for i := range result.ContentParts {
		result.ContentParts[i] = part
	}
	got, err = BuildMessagesWithByteBudget(history, nil, "question", "mock", "mock", 32000, 4096)
	must.NoErr(t, err)
	wire, err = json.Marshal(got)
	must.NoErr(t, err)
	if strings.Contains(string(wire), home) {
		t.Error("missing frame marker leaked the upload path")
	}
	if len(wire) > 4096 {
		t.Fatalf("missing frame markers exceeded prompt budget: %d bytes", len(wire))
	}
}

func TestSideReplayReservesTextBeforeToolImages(t *testing.T) {
	frame := core.ToolContentPart{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: "YWJj"}}
	history := sideFrameHistory(frame)
	history[2].Parts[0].ToolResult.ContentParts = []core.ToolContentPart{frame, frame, frame}
	// The 3,200-token replay budget fits two frames alone, but only one
	// alongside the user turn and required side-question framing.
	history[0] = core.UserText(strings.Repeat("ask ", 500))
	got, err := BuildMessages(history, nil, "what changed?", "mock", "mock", 4000)
	must.NoErr(t, err)
	if len(got) != 5 || core.MessageText(got[0]) != core.MessageText(history[0]) || core.MessageText(got[4]) != "what changed?" {
		t.Fatal("images displaced conversation text")
	}
	result := got[2].Parts[0].ToolResult
	if !core.ToolResultHasImageData(result) || strings.Count(core.ToolResultTextContent(result), "[tool image omitted: helper budget]") != 2 {
		t.Fatalf("expected one frame and two budget markers: %+v", result)
	}
}
