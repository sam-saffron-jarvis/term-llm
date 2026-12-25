package serve

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

// A hosted child's human prompts travel on the parent's transport. Each kind
// must pause the requesting child as well as the parent.
func TestHostedChildApprovalLandsOnParentRun(t *testing.T) {
	outside := t.TempDir()
	file := filepath.Join(outside, "outside.txt")
	must.NoErr(t, os.WriteFile(file, []byte("hello"), 0600))
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
	}{
		{"path approval", "read_file", map[string]any{"path": file}},
		{"workspace grant", tools.ManageWorkspaceToolName, map[string]any{"action": "grant", "path": outside, "reason": "compare a reference checkout"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, observer := newChildAskUserToolFixture(t, "read_file", "")
			clock := newFakeActiveClock()
			f.srv.responseActiveNow = clock.now
			f.srv.shutdownCh = make(chan struct{})
			defer func() {
				if f.srv.responseLifecycleCancel != nil {
					f.srv.responseLifecycleCancel()
					f.srv.responseLifecycleWG.Wait()
				}
			}()
			configureServeRuntimeTools(f.env.runtime, serveAgentRuntimeOptions{hasWeb: true})
			f.env.runtime.toolMgr.ApprovalMgr.SetApprovalMode(tools.ModePrompt)
			observer.providers = map[string]*mockprovider.MockProvider{"read outside": mockprovider.NewMockProvider("debug").AddToolCall("outside", tc.tool, tc.args).AddTextResponse("done")}
			f.env.runtime.spawnRunner.SetChildRunObserver(observer)
			parent := newResponseRun("resp_parent_approval", f.parent.ID, "", "fast", 0, nil)
			timeTestRun(parent, clock)
			clock.advance(2 * time.Second)
			ctx, cancel := context.WithTimeout(withResponseRunContext(f.ctx, parent), 5*time.Second)
			defer cancel()
			f.env.runtime.approvalCtx = ctx
			prompts := make(chan string, 1)
			f.env.runtime.approvalEventFunc = func(event string, payload map[string]any) error {
				if err := parent.appendEvent(event, payload); err != nil {
					return err
				}
				if event == "response.approval.prompt" {
					prompts <- stringValue(payload["approval_id"])
				}
				return nil
			}
			done := make(chan error, 1)
			go func() {
				_, err := f.spawn.Execute(ctx, []byte(`{"agent_name":"drill-child","prompt":"read outside","wait":10}`))
				done <- err
			}()
			var approval string
			select {
			case approval = <-prompts:
			case err := <-done:
				t.Fatalf("child exited without prompting: %v", err)
			case <-ctx.Done():
				t.Fatal("child approval never reached parent")
			}
			childID := observer.providers["read outside"].RecordedRequests()[0].SessionID
			child := f.srv.responseRuns.latestRun(childID)
			if child == nil || child.hasPendingInteraction("approval", approval) || !parent.hasPendingInteraction("approval", approval) {
				t.Fatal("expected a child tool's approval prompt only on the parent recovery set")
			}
			clock.advance(time.Minute)
			checkActiveRun(t, parent, 2*time.Second, true)
			checkActiveRun(t, child, 0, true)
			must.NoErr(t, f.env.runtime.submitApproval("", approval, 0, true, false))
			parent.recordResolvedInteraction("approval", approval, "cancelled-by-user")
			select {
			case err := <-done:
				must.NoErr(t, err)
			case <-ctx.Done():
				t.Fatal("child did not unblock")
			}
		})
	}
}

// Gate the next provider call after the grandchild's tool has unblocked, so the
// intermediate run is still live when we sample its resumed stopwatch.
type approvalResumeProvider struct {
	*mockprovider.MockProvider
	resumed, release chan struct{}
}

func (p *approvalResumeProvider) Stream(ctx context.Context, r core.Request) (core.Stream, error) {
	if p.CurrentTurn() == 1 {
		close(p.resumed)
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return p.MockProvider.Stream(ctx, r)
}

type approvalLineageObserver struct {
	host      childRunObserver
	providers map[string]core.Provider
}

func (o approvalLineageObserver) ChildRunStarted(info childRunInfo) childRunSession {
	return &childAskUserToolSession{childRunSession: o.host.ChildRunStarted(info), provider: o.providers[info.Prompt]}
}

func TestHostedGrandchildApprovalPausesAndResumesLineage(t *testing.T) {
	f, _ := newChildAskUserToolFixture(t, "read_file, spawn_agent", "")
	clock := newFakeActiveClock()
	f.srv.responseActiveNow = clock.now
	f.srv.shutdownCh = make(chan struct{})
	f.srv.responseLifecycleOnce.Do(func() {})
	configureServeRuntimeTools(f.env.runtime, serveAgentRuntimeOptions{hasWeb: true})
	f.env.runtime.toolMgr.ApprovalMgr.SetApprovalMode(tools.ModePrompt)
	file := filepath.Join(t.TempDir(), "outside.txt")
	must.NoErr(t, os.WriteFile(file, []byte("hello"), 0600))
	intermediate := &approvalResumeProvider{MockProvider: mockprovider.NewMockProvider("debug").AddToolCall("spawn-grandchild", tools.SpawnAgentToolName, map[string]any{"agent_name": "drill-child", "prompt": "grandchild", "wait": 10}).AddTextResponse("intermediate done").AddTextResponse("notice done"), resumed: make(chan struct{}), release: make(chan struct{})}
	grandchild := mockprovider.NewMockProvider("debug").AddToolCall("read-outside", "read_file", map[string]any{"path": file}).AddTextResponse("grandchild done")
	f.env.runtime.spawnRunner.SetChildRunObserver(approvalLineageObserver{host: f.srv.ensureChildRuns(), providers: map[string]core.Provider{"intermediate": intermediate, "grandchild": grandchild}})
	// The originating parent context keeps the lineage, but this is not an active
	// response in the host manager (as when a background child outlives a reply).
	parent := newResponseRun("parent", f.parent.ID, "", "fast", 0, nil)
	timeTestRun(parent, clock)
	clock.advance(time.Second)
	ctx, cancel := context.WithTimeout(withResponseRunContext(f.ctx, parent), 5*time.Second)
	defer cancel()
	f.env.runtime.approvalCtx = ctx
	prompts := make(chan string, 1)
	f.env.runtime.approvalEventFunc = func(event string, data map[string]any) error {
		if err := parent.appendEvent(event, data); err != nil {
			return err
		}
		if event == "response.approval.prompt" {
			prompts <- stringValue(data["approval_id"])
		}
		return nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.spawn.Execute(ctx, []byte(`{"agent_name":"drill-child","prompt":"intermediate","wait":10}`))
		done <- err
	}()
	var approval string
	select {
	case approval = <-prompts:
	case err := <-done:
		t.Fatalf("intermediate exited before grandchild approval: %v", err)
	case <-ctx.Done():
		t.Fatal("no grandchild approval")
	}
	midID := intermediate.RecordedRequests()[0].SessionID
	child := f.srv.responseRuns.latestRun(midID)
	leaf := f.srv.responseRuns.latestRun(grandchild.RecordedRequests()[0].SessionID)
	if child == nil || leaf == nil || child.hasPendingInteraction("approval", approval) || leaf.hasPendingInteraction("approval", approval) || !parent.hasPendingInteraction("approval", approval) {
		t.Fatal("expected pending approval only on parent transport")
	}
	clock.advance(time.Minute)
	checkActiveRun(t, parent, time.Second, true)
	checkActiveRun(t, child, 0, true)
	checkActiveRun(t, leaf, 0, true)
	projection, err := f.srv.projectSessionChildren(ctx, f.parent.ID)
	if err != nil || len(projection.Items) != 1 || projection.Items[0].SessionID != midID || !projection.Items[0].Attention {
		t.Errorf("background child needs approval in projection: %+v, %v", projection, err)
	}
	must.NoErr(t, f.env.runtime.submitApproval("", approval, 0, true, false))
	parent.recordResolvedInteraction("approval", approval, "cancelled-by-user")
	select {
	case <-intermediate.resumed:
	case <-ctx.Done():
		t.Fatal("intermediate did not resume")
	}
	clock.advance(3 * time.Second)
	checkActiveRun(t, child, 3*time.Second, false)
	projection, err = f.srv.projectSessionChildren(ctx, f.parent.ID)
	if err != nil || len(projection.Items) != 1 || projection.Items[0].Attention {
		t.Errorf("child still needs attention after approval: %+v, %v", projection, err)
	}
	close(intermediate.release)
	select {
	case err := <-done:
		must.NoErr(t, err)
	case <-ctx.Done():
		t.Fatal("nested run did not settle")
	}
	clock.advance(2 * time.Second)
	checkActiveRun(t, parent, 6*time.Second, false)
}
