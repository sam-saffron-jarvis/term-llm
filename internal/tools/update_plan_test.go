package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	planpkg "github.com/term-llm/term-llm/internal/plan"
	"github.com/term-llm/term-llm/internal/testutil"
)

type testPlanStore struct {
	snapshots map[string]planpkg.Snapshot
	versions  map[string]int64
	saveErr   error
	loads     int
	saves     int
	deletes   int
}

type blockingPlanStore struct {
	blocked chan struct{}
	release chan struct{}
}

func (s *blockingPlanStore) LoadPlanSnapshot(_ context.Context, sessionID string) (planpkg.Snapshot, int64, error) {
	if sessionID == "blocked" {
		close(s.blocked)
		<-s.release
	}
	return planpkg.Snapshot{}, 0, nil
}

func (*blockingPlanStore) SavePlanSnapshot(context.Context, string, planpkg.Snapshot) (int64, error) {
	return 0, nil
}

func (*blockingPlanStore) DeletePlanSnapshot(context.Context, string) error { return nil }

func newTestPlanStore() *testPlanStore {
	return &testPlanStore{snapshots: make(map[string]planpkg.Snapshot), versions: make(map[string]int64)}
}

func (s *testPlanStore) LoadPlanSnapshot(_ context.Context, sessionID string) (planpkg.Snapshot, int64, error) {
	s.loads++
	return s.snapshots[sessionID], s.versions[sessionID], nil
}

func (s *testPlanStore) SavePlanSnapshot(_ context.Context, sessionID string, snapshot planpkg.Snapshot) (int64, error) {
	s.saves++
	if s.saveErr != nil {
		return 0, s.saveErr
	}
	s.versions[sessionID]++
	s.snapshots[sessionID] = snapshot
	return s.versions[sessionID], nil
}

func (s *testPlanStore) DeletePlanSnapshot(_ context.Context, sessionID string) error {
	s.deletes++
	delete(s.snapshots, sessionID)
	delete(s.versions, sessionID)
	return nil
}

func TestUpdatePlanToolSpec(t *testing.T) {
	tool := NewUpdatePlanTool(NewPlanController(nil))
	spec := tool.Spec()
	if spec.Name != UpdatePlanToolName {
		t.Fatalf("name = %q", spec.Name)
	}
	for _, want := range []string{`"plan"`, `"step"`, `"status"`, `In each item, use exactly "step" and "status"`} {
		if !strings.Contains(spec.Description, want) {
			t.Fatalf("description missing %q: %q", want, spec.Description)
		}
	}
	if got := spec.Schema["required"]; !reflect.DeepEqual(got, []string{"plan"}) {
		t.Fatalf("required = %#v", got)
	}
	properties := spec.Schema["properties"].(map[string]any)
	planSchema := properties["plan"].(map[string]any)
	if planSchema["maxItems"] != 20 {
		t.Fatalf("maxItems = %#v", planSchema["maxItems"])
	}
	itemProps := planSchema["items"].(map[string]any)["properties"].(map[string]any)
	status := itemProps["status"].(map[string]any)
	if !reflect.DeepEqual(status["enum"], []string{"pending", "in_progress", "completed"}) {
		t.Fatalf("status enum = %#v", status["enum"])
	}
}

func TestUpdatePlanToolExecutePersistsAndClears(t *testing.T) {
	store := newTestPlanStore()
	controller := NewPlanController(store)
	tool := NewUpdatePlanTool(controller)
	ctx := core.ContextWithSessionID(context.Background(), "session-1")

	output, err := tool.Execute(ctx, json.RawMessage(`{"explanation":"starting","plan":[{"step":"Inspect","status":"in_progress"}]}`))
	if err != nil {
		t.Fatalf("Execute update: %v", err)
	}
	if output.Content != "Plan updated" || store.saves != 1 {
		t.Fatalf("update output/store = %#v saves=%d", output, store.saves)
	}
	if got := store.snapshots["session-1"].Plan[0].Step; got != "Inspect" {
		t.Fatalf("stored plan step = %q", got)
	}

	output, err = tool.Execute(ctx, json.RawMessage(`{"plan":[]}`))
	if err != nil {
		t.Fatalf("Execute clear: %v", err)
	}
	if output.Content != "Plan cleared" || store.deletes != 1 {
		t.Fatalf("clear output/store = %#v deletes=%d", output, store.deletes)
	}
	if _, ok := store.snapshots["session-1"]; ok {
		t.Fatal("cleared plan remains stored")
	}
}

func TestUpdatePlanToolDoesNotCommitOnPersistenceFailure(t *testing.T) {
	store := newTestPlanStore()
	store.saveErr = errors.New("disk full")
	controller := NewPlanController(store)
	tool := NewUpdatePlanTool(controller)
	ctx := core.ContextWithSessionID(context.Background(), "session-1")

	_, err := tool.Execute(ctx, json.RawMessage(`{"plan":[{"step":"Inspect","status":"pending"}]}`))
	if err == nil || !strings.Contains(err.Error(), "persist plan") {
		t.Fatalf("Execute error = %v", err)
	}
	if got := planContext(t, tool, "session-1", core.UserText("continue")); got.Plan != "" {
		t.Fatalf("failed persistence changed in-memory snapshot: %q", got.Plan)
	}
}

func TestUpdatePlanToolValidationErrorExplainsExactShape(t *testing.T) {
	tool := NewUpdatePlanTool(NewPlanController(nil))
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "steps alias", raw: `{"steps":[{"id":"inspect","title":"Inspect code","status":"in_progress"}]}`, want: `unknown field "steps"`},
		{name: "string plan", raw: `{"plan":"Inspect code","steps":[]}`, want: "cannot unmarshal string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tool.Execute(context.Background(), json.RawMessage(tt.raw))
			if err == nil {
				t.Fatal("invalid plan shape accepted")
			}
			message := err.Error()
			for _, want := range []string{
				tt.want,
				`required array field "plan"`,
				`Use exactly "step" and "status" in each plan item`,
				`{"explanation":"optional concise reason","plan":[{"step":"Inspect code","status":"in_progress"}]}`,
			} {
				if !strings.Contains(message, want) {
					t.Fatalf("error missing %q: %v", want, err)
				}
			}
		})
	}
}

func TestUpdatePlanToolValidationAndPreview(t *testing.T) {
	tool := NewUpdatePlanTool(NewPlanController(nil))
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"plan":[{"step":"A","status":"in_progress"},{"step":"B","status":"in_progress"}]}`)); err == nil {
		t.Fatal("multiple in-progress steps accepted")
	}
	preview := tool.Preview(json.RawMessage(`{"explanation":"moving on","plan":[{"step":"A","status":"pending"}]}`))
	if !strings.Contains(preview, "1 step") {
		t.Fatalf("Preview() = %q", preview)
	}
	if got := tool.Preview(json.RawMessage(`not json`)); got != "(update plan)" {
		t.Fatalf("invalid Preview() = %q", got)
	}
}

func TestPlanControllersIsolateParentAndChildSessions(t *testing.T) {
	store := newTestPlanStore()
	parent := NewUpdatePlanTool(NewPlanController(store))
	child := NewUpdatePlanTool(NewPlanController(store))
	parentCtx := core.ContextWithSessionID(context.Background(), "parent-session")
	childCtx := core.ContextWithSessionID(context.Background(), "child-session")

	if _, err := parent.Execute(parentCtx, json.RawMessage(`{"plan":[{"step":"Parent work","status":"in_progress"}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := child.Execute(childCtx, json.RawMessage(`{"plan":[{"step":"Child work","status":"in_progress"}]}`)); err != nil {
		t.Fatal(err)
	}
	if got := store.snapshots["parent-session"].Plan[0].Step; got != "Parent work" {
		t.Fatalf("parent snapshot = %q", got)
	}
	if got := store.snapshots["child-session"].Plan[0].Step; got != "Child work" {
		t.Fatalf("child snapshot = %q", got)
	}
	if _, err := child.Execute(childCtx, json.RawMessage(`{"plan":[]}`)); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.snapshots["child-session"]; ok {
		t.Fatal("child clear left child snapshot")
	}
	if got := store.snapshots["parent-session"].Plan[0].Step; got != "Parent work" {
		t.Fatalf("child clear mutated parent snapshot: %q", got)
	}
}

func TestUpdatePlanRestoresAcrossControllerRestartOnlyWhenCallable(t *testing.T) {
	store := newTestPlanStore()
	store.snapshots["resume"] = planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Resume work", Status: planpkg.StatusInProgress}}}
	store.versions["resume"] = 4

	provider := mockprovider.NewMockProvider("mock").AddTextResponse("continuing")
	tool := NewUpdatePlanTool(NewPlanController(store))
	eng := engine.NewEngine(provider, nil)
	eng.RegisterTool(tool)
	stream, err := eng.Stream(context.Background(), core.Request{
		SessionID: "resume",
		Messages:  []core.Message{core.UserText("continue")},
		Tools:     []core.ToolSpec{tool.Spec()},
	})
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			t.Fatal(recvErr)
		}
	}
	_ = stream.Close()
	requests := provider.RecordedRequests()
	restored := false
	if len(requests) == 1 {
		for _, message := range requests[0].Messages {
			if message.Role == core.RoleDeveloper && strings.Contains(core.MessageText(message), "Resume work") {
				restored = true
			}
		}
	}
	if !restored {
		t.Fatalf("resumed provider request = %#v", requests)
	}

	filteredStore := newTestPlanStore()
	filteredTool := NewUpdatePlanTool(NewPlanController(filteredStore))
	filteredProvider := mockprovider.NewMockProvider("mock").AddTextResponse("plain")
	filteredEngine := engine.NewEngine(filteredProvider, nil)
	filteredEngine.RegisterTool(filteredTool)
	stream, err = filteredEngine.Stream(context.Background(), core.Request{SessionID: "resume", Messages: []core.Message{core.UserText("plain")}})
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			t.Fatal(recvErr)
		}
	}
	_ = stream.Close()
	if filteredStore.loads != 0 {
		t.Fatalf("unavailable plan tool loaded store %d times", filteredStore.loads)
	}
}

// Nobody saves the plan and its guidance. Once the call that made the plan is
// gone, the model gets both again with the next message, and there they stay.
func TestPlanContextKeepsHistoryAfterCompaction(t *testing.T) {
	for _, guidance := range []int{0, 1} {
		t.Run(fmt.Sprintf("guidance=%d", guidance), func(t *testing.T) {
			controller := NewPlanController(nil)
			controller.SetPromptGuidance(guidance > 0)
			c := testutil.NewConversation(t, core.Capabilities{ToolCalls: true, ManagesOwnContext: true}, NewUpdatePlanTool(controller))
			c.Provider.AddToolCall("plan", UpdatePlanToolName, map[string]any{"plan": []map[string]string{{"step": "Do the thing", "status": "in_progress"}}})
			c.Provider.AddTextResponse(strings.Repeat("old words ", 9000))
			c.Send(core.UserText("Make a plan."))
			c.Provider.AddError(&core.HistoryTooLargeError{Budget: 6000}).AddTextResponse("ok")
			c.Send(core.UserText("Go on."))
			c.Provider.AddTextResponse("ok")
			texts := testutil.MessageTexts(c.Send(core.UserText("Next."))[0].Messages)
			for text, want := range map[string]int{"<current_execution_plan>": 1, "<update_plan_guidance>": guidance} {
				if got := strings.Count(strings.Join(texts, "\n"), text); got != want {
					t.Errorf("%s: got %d, want %d in %q", text, got, want, texts)
				}
			}
		})
	}
}

func TestPlanControllerPromptGuidanceIsCallableOnlyContext(t *testing.T) {
	controller := NewPlanController(nil)
	tool := NewUpdatePlanTool(controller)
	if got := planContext(t, tool, "", core.UserText("implement")); got != (core.TurnContext{}) {
		t.Fatalf("context without guidance = %#v", got)
	}
	controller.SetPromptGuidance(true)
	got := planContext(t, tool, "", core.UserText("implement"))
	if got != (core.TurnContext{PlanGuidance: got.PlanGuidance}) {
		t.Fatalf("callable guidance = %#v", got)
	}
	for _, want := range []string{
		"<update_plan_guidance>",
		`{"explanation":"optional concise reason","plan":[{"step":"Inspect code","status":"in_progress"}]}`,
		`use only the optional "explanation" alongside it`,
		`Set "plan" to an array`,
		`use exactly "step" for its text and "status" for its state`,
	} {
		if !strings.Contains(got.PlanGuidance, want) {
			t.Fatalf("guidance missing %q: %q", want, got.PlanGuidance)
		}
	}
}

func TestPlanControllerRestoresOnlyActiveMissingContext(t *testing.T) {
	store := newTestPlanStore()
	store.snapshots["session-1"] = planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Keep working", Status: planpkg.StatusInProgress}}}
	store.versions["session-1"] = 3
	tool := NewUpdatePlanTool(NewPlanController(store))

	for range 2 {
		if got := planContext(t, tool, "session-1", core.UserText("continue")); !strings.Contains(got.Plan, "Keep working") {
			t.Fatalf("restored plan = %q", got.Plan)
		}
	}
	if store.loads != 1 {
		t.Fatalf("plan loaded %d times", store.loads)
	}
}

func TestPlanControllerSkipsHistoryAndCompletedPlans(t *testing.T) {
	store := newTestPlanStore()
	active := planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Old persisted", Status: planpkg.StatusPending}}}
	store.snapshots["session-1"] = active
	store.versions["session-1"] = 1
	tool := NewUpdatePlanTool(NewPlanController(store))

	if got := planContext(t, tool, "session-1", planUpdate(`{"plan":[{"step":"Already represented","status":"in_progress"}]}`)...); got.Plan != "" {
		t.Fatalf("repeated a plan the transcript has: %q", got.Plan)
	}
	if store.saves != 1 || store.snapshots["session-1"].Plan[0].Step != "Already represented" {
		t.Fatalf("history snapshot did not reconcile durable state: saves=%d snapshot=%#v", store.saves, store.snapshots["session-1"])
	}

	if got := planContext(t, tool, "session-1", compactionSummary("Summary.")); !strings.Contains(got.Plan, "Already represented") {
		t.Fatalf("plan after compaction = %q", got.Plan)
	}

	completedStore := newTestPlanStore()
	completedStore.snapshots["done"] = planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Finished", Status: planpkg.StatusCompleted}}}
	completedStore.versions["done"] = 1
	completedTool := NewUpdatePlanTool(NewPlanController(completedStore))
	if got := planContext(t, completedTool, "done", core.UserText("next")); got.Plan != "" {
		t.Fatalf("completed plan was restored: %q", got.Plan)
	}
}

func TestPlanControllerDoesNotBlockOtherSessionsDuringStoreIO(t *testing.T) {
	store := &blockingPlanStore{
		blocked: make(chan struct{}),
		release: make(chan struct{}),
	}
	tool := NewUpdatePlanTool(NewPlanController(store))
	blockedDone := make(chan error, 1)
	go func() {
		blockedDone <- tool.PrepareRequestContext(context.Background(), &core.Request{SessionID: "blocked", Messages: []core.Message{core.UserText("wait")}})
	}()
	select {
	case <-store.blocked:
	case <-time.After(time.Second):
		t.Fatal("blocked session never reached store")
	}

	fastDone := make(chan error, 1)
	go func() {
		fastDone <- tool.PrepareRequestContext(context.Background(), &core.Request{SessionID: "fast", Messages: []core.Message{core.UserText("go")}})
	}()
	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatalf("fast session restore: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		close(store.release)
		<-blockedDone
		t.Fatal("slow store I/O for one session blocked another session")
	}
	close(store.release)
	if err := <-blockedDone; err != nil {
		t.Fatalf("blocked session restore: %v", err)
	}
}

func TestPlanControllerStoreAttachmentDoesNotResurrectClearedPlan(t *testing.T) {
	controller := NewPlanController(nil)
	tool := NewUpdatePlanTool(controller)
	ctx := core.ContextWithSessionID(context.Background(), "session-1")
	if _, err := tool.Execute(ctx, json.RawMessage(`{"plan":[{"step":"Temporary","status":"in_progress"}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Execute(ctx, json.RawMessage(`{"plan":[]}`)); err != nil {
		t.Fatal(err)
	}

	store := newTestPlanStore()
	store.snapshots["session-1"] = planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Stale durable plan", Status: planpkg.StatusInProgress}}}
	store.versions["session-1"] = 7
	controller.SetStore(store)
	if got := planContext(t, tool, "session-1", core.UserText("continue")); store.loads != 0 || got.Plan != "" {
		t.Fatalf("cleared plan was reloaded: loads=%d plan=%q", store.loads, got.Plan)
	}
}

func TestPlanControllerDoesNotLeakBlankSessionStateIntoFreshRun(t *testing.T) {
	tool := NewUpdatePlanTool(NewPlanController(nil))
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"plan":[{"step":"First run only","status":"in_progress"}]}`)); err != nil {
		t.Fatal(err)
	}
	if got := planContext(t, tool, "", compactionSummary("Summary.")); !strings.Contains(got.Plan, "First run only") {
		t.Fatalf("compacted run lost its plan: %q", got.Plan)
	}
	if got := planContext(t, tool, "", core.UserText("unrelated run")); got.Plan != "" {
		t.Fatalf("blank-session plan leaked into fresh run: %q", got.Plan)
	}
}

// planContext returns what the model is told about the plan.
func planContext(t *testing.T, tool *UpdatePlanTool, sessionID string, messages ...core.Message) core.TurnContext {
	t.Helper()
	req := core.Request{SessionID: sessionID, Messages: slices.Clone(messages)}
	if err := tool.PrepareRequestContext(context.Background(), &req); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(req.Messages, messages) {
		t.Fatalf("plan context changed the messages: %#v", req.Messages)
	}
	return req.TurnContext
}

// planUpdate returns a successful update_plan call.
func planUpdate(args string) []core.Message {
	call := core.ToolCall{ID: "call", Name: UpdatePlanToolName, Arguments: json.RawMessage(args)}
	return []core.Message{
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &call}}},
		core.ToolResultMessage(call.ID, call.Name, "ok", nil),
	}
}

func compactionSummary(text string) core.Message {
	return core.UserText("[Context Compaction]\n" + text)
}

func TestPlanControllerReconcilesHistoryClearToStore(t *testing.T) {
	store := newTestPlanStore()
	store.snapshots["session-1"] = planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Stale", Status: planpkg.StatusInProgress}}}
	store.versions["session-1"] = 2
	tool := NewUpdatePlanTool(NewPlanController(store))
	if got := planContext(t, tool, "session-1", planUpdate(`{"plan":[]}`)...); got.Plan != "" || store.deletes != 1 {
		t.Fatalf("history clear did not delete durable state: deletes=%d plan=%q", store.deletes, got.Plan)
	}
}

func TestUpdatePlanIsOptInAndNonMutating(t *testing.T) {
	if containsToolName(StandardToolNames(), UpdatePlanToolName) {
		t.Fatal("update_plan appeared in standard tools")
	}
	if !containsToolName(ValidToolNames(), UpdatePlanToolName) {
		t.Fatal("update_plan missing from opt-in/valid names")
	}
	if !ValidToolName(UpdatePlanToolName) {
		t.Fatal("update_plan rejected by validation")
	}
	if GetToolKind(UpdatePlanToolName) != KindSessionState {
		t.Fatalf("kind = %q", GetToolKind(UpdatePlanToolName))
	}
	for _, kind := range MutatorKinds {
		if kind == KindSessionState {
			t.Fatal("session-state tool included in filesystem mutators")
		}
	}
}

func containsToolName(names []string, name string) bool {
	for _, candidate := range names {
		if candidate == name {
			return true
		}
	}
	return false
}
