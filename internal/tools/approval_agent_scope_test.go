package tools

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAgentApprovalScopeBindsFirstToolAndSharesPromptLock(t *testing.T) {
	parent := NewApprovalManager(&ToolPermissions{})
	firstDir, secondDir := t.TempDir(), t.TempDir()
	parent.dirCache.Set(firstDir, ProceedAlways, false)
	first := parent.CloneForAgentRun("parent-one")
	if first.workspaceSessionID != "parent-one" || parent.workspaceSessionID != "parent-one" {
		t.Fatalf("first-tool scope was not bound: %q / %q", first.workspaceSessionID, parent.workspaceSessionID)
	}
	if !first.dirCache.IsPathInApprovedDir(firstDir, false) {
		t.Fatal("first child lost parent's approval")
	}
	if first.PromptLock() != parent.PromptLock() {
		t.Fatal("child prompts do not serialize with parent")
	}
	must.NoErr(t, parent.ConfigureWorkspacePersistence(context.Background(), nil, "parent-two"))
	parent.dirCache.Set(secondDir, ProceedAlways, false)
	second := parent.CloneForAgentRun("parent-two")
	if !second.dirCache.IsPathInApprovedDir(secondDir, false) {
		t.Fatal("second parent's child lost its approvals")
	}
	if second.dirCache.IsPathInApprovedDir(firstDir, false) {
		t.Fatal("second parent's child inherited first parent's approval")
	}
	if first.PromptLock() != second.PromptLock() {
		t.Fatal("concurrent child prompts are not serialized")
	}
}

func TestAgentApprovalScopesIsolateConcurrentParents(t *testing.T) {
	parent := NewApprovalManager(&ToolPermissions{})
	firstDir, secondDir := t.TempDir(), t.TempDir()
	parent.BindWorkspaceSessionID("parent-one")
	parent.dirCache.Set(firstDir, ProceedAlways, false)
	first := parent.CloneForAgentRun("parent-one")
	must.NoErr(t, parent.ConfigureWorkspacePersistence(context.Background(), nil, "parent-two"))
	parent.dirCache.Set(secondDir, ProceedAlways, false)
	second := parent.CloneForAgentRun("parent-two")
	if first.workspaceSessionID != "parent-one" || second.workspaceSessionID != "parent-two" {
		t.Fatalf("child approvals changed scope: %q, %q", first.workspaceSessionID, second.workspaceSessionID)
	}
	if first.dirCache.IsPathInApprovedDir(secondDir, false) {
		t.Fatal("detached child observed later parent's grant")
	}
	if second.dirCache.IsPathInApprovedDir(firstDir, false) {
		t.Fatal("second parent inherited first parent's grant")
	}
}
