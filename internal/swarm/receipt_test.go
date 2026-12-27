package swarm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Decode the public wire shape independently of Result's JSON tags.
type receiptTestMember struct {
	ID            string `json:"id"`
	Agent         string `json:"agent"`
	AgentID       string `json:"agent_id"`
	Handle        string `json:"handle"`
	Status        string `json:"status"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Output        string `json:"output"`
	Error         string `json:"error"`
	ResultPending bool   `json:"result_pending"`
}

type receiptTestWire struct {
	ID      string              `json:"id"`
	Status  string              `json:"status"`
	Counts  map[string]int      `json:"counts"`
	Members []receiptTestMember `json:"members"`
}

func TestCodeReceiptRosterOrderAndMetadata(t *testing.T) {
	for _, n := range []int{20, 128} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			plan, results := makeReceiptTestRoster(n)
			want := make([]receiptTestMember, n)
			for i, result := range results {
				if n == 20 {
					result.Output = fmt.Sprintf("answer %d", i+1)
				}
				want[i] = receiptTestMember{
					ID: result.ID, Agent: plan.Members[i].Agent, AgentID: result.AgentID,
					Handle: result.Handle, Status: "completed", Provider: result.Provider,
					Model: result.Model, Output: result.Output,
				}
				results[i] = result
			}
			slices.Reverse(results)

			got := readTestCodeReceipt(t, plan, results)
			if got.Status != "completed" || got.Counts["completed"] != n {
				t.Fatalf("receipt status=%q counts=%v; want %d completed", got.Status, got.Counts, n)
			}
			for i, member := range got.Members {
				if member != want[i] {
					t.Errorf("members[%d] = %+v, want %+v", i, member, want[i])
				}
			}
		})
	}
}

func TestCodeReceiptMixedAndFailed(t *testing.T) {
	plan, _ := makeReceiptTestRoster(4)
	pending := Result{ID: "w01", AgentID: "native-pending", Handle: "pending-handle", Status: "completed", ResultPending: true}
	failed := Result{ID: "w02", AgentID: "native-failed", Status: "failed", Error: "runner error"}
	notStarted := Result{ID: "w03", Error: "start denied"}
	limited := Result{ID: "w04", AgentID: "native-limited", Status: "turn_limit", Error: "turn budget reached"}
	got := readTestCodeReceipt(t, plan, []Result{limited, failed, pending, notStarted})
	if got.Status != "partial" || got.Counts["completed"] != 1 || got.Counts["failed"] != 1 ||
		got.Counts["not_started"] != 1 || got.Counts["turn_limit"] != 1 {
		t.Fatalf("mixed receipt status=%q counts=%v; want partial with one member of each status", got.Status, got.Counts)
	}
	if member := got.Members[0]; !member.ResultPending || member.Status != "completed" || member.Output != "" ||
		member.AgentID != pending.AgentID || member.Handle != pending.Handle {
		t.Errorf("pending member not preserved: %+v", member)
	}
	for i, want := range []Result{failed, notStarted, limited} {
		status := want.Status
		if status == "" {
			status = "not_started"
		}
		if member := got.Members[i+1]; member.ID != want.ID || member.AgentID != want.AgentID || member.Status != status || member.Error != want.Error {
			t.Errorf("failed member not preserved: %+v, expected %q with status %q and error %q", member, want.ID, status, want.Error)
		}
	}

	plan.Members = plan.Members[1:]
	got = readTestCodeReceipt(t, plan, []Result{limited, failed, notStarted})
	if got.Status != "failed" || got.Counts["completed"] != 0 {
		t.Fatalf("receipt with no completed members: status=%q counts=%v", got.Status, got.Counts)
	}
}

func TestCodeReceiptRejectsMismatchedIDs(t *testing.T) {
	plan, results := makeReceiptTestRoster(2)
	for _, tt := range []struct {
		name    string
		results []Result
	}{
		{name: "missing", results: results[:1]},
		{name: "duplicate instead of second", results: []Result{results[0], results[0]}},
		{name: "native ID instead of member ID", results: []Result{results[0], {ID: results[1].AgentID}}},
		{name: "extra", results: []Result{results[0], results[1], {ID: "w03"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if raw, err := CodeReceipt("receipt-test", plan, tt.results); err == nil {
				t.Fatalf("accepted mismatched results: %s", raw)
			}
		})
	}
}

func TestCodeReceiptRejectsEscapedOversize(t *testing.T) {
	plan, results := makeReceiptTestRoster(1)
	// The text itself is under the cap, but NUL bytes require six-byte
	// Unicode escapes in JSON strings.
	results[0].Output = strings.Repeat("\x00", 50<<10)
	if raw, err := CodeReceipt("receipt-test", plan, results); err == nil {
		t.Fatalf("accepted oversized output, encoded receipt is %d bytes", len(raw))
	}
}

func makeReceiptTestRoster(n int) (Plan, []Result) {
	plan := Plan{Members: make([]Member, n), Source: "unexposed-module-source"}
	results := make([]Result, n)
	for i := range n {
		id := fmt.Sprintf("w%02d", i+1)
		agent := [...]string{"developer", "codebase"}[i%2]
		plan.Members[i] = Member{ID: id, Agent: agent, Model: "unresolved-model", Prompt: "unexposed-member-prompt"}
		results[i] = Result{
			ID: id, Agent: "untrusted-worker-name", AgentID: "native-" + id, Handle: "handle-" + id,
			Status: "completed", Provider: "receipt-test-provider", Model: "resolved-model",
		}
	}
	return plan, results
}

func readTestCodeReceipt(t *testing.T, plan Plan, results []Result) receiptTestWire {
	t.Helper()
	const id = "receipt-test"
	raw, err := CodeReceipt(id, plan, results)
	must.NoErr(t, err, "CodeReceipt")
	if len(raw) > 256<<10 {
		t.Fatalf("receipt exceeds 256 KiB: %d bytes", len(raw))
	}
	for _, marker := range []string{"unexposed-member-prompt", "unexposed-module-source"} {
		if bytes.Contains(raw, []byte(marker)) {
			t.Errorf("receipt exposed %s", marker)
		}
	}
	var got receiptTestWire
	must.NoErr(t, json.Unmarshal(raw, &got), "decode receipt")
	if n := len(plan.Members); got.ID != id || got.Counts["total"] != n || len(got.Members) != n {
		t.Fatalf("receipt id=%q counts=%v len(members)=%d; want id=%q total=%d", got.ID, got.Counts, len(got.Members), id, n)
	}
	return got
}
