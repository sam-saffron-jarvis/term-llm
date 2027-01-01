package swarm

import (
	"context"
	"encoding/json"
	"fmt"
)

const (
	codeReceiptMaxBytes = 256 << 10

	// CodeReceiptMemberMaxBytes budgets each worker's final JSON Result,
	// including metadata and any pending flag. At 128 members this leaves
	// room for the native receipt ID, status counts, and JSON framing.
	CodeReceiptMemberMaxBytes = 2000
)

type codeReceipt struct {
	ID         string         `json:"id"`
	Status     string         `json:"status"`
	Counts     map[string]int `json:"counts"`
	BoardPosts int            `json:"board_posts"`
	Members    []Result       `json:"members"`
}

// ExecuteCodeMode runs a validated swarm and returns its receipt. Only the
// number of worker posts goes into the receipt, not their contents or read cursors.
func ExecuteCodeMode(ctx context.Context, plan Plan, concurrency int, board *Board, worker Worker) (json.RawMessage, error) {
	results := make([]Result, 0, len(plan.Members))
	err := execute(ctx, plan, concurrency, board, worker, func(result Result) error {
		results = append(results, result)
		return nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	// A complete execution may report member failures; those belong in the receipt.
	if err != nil && len(results) != len(plan.Members) {
		return nil, err
	}
	return encodeCodeReceipt(board.id, plan, results, board.memberPostCount())
}

// encodeCodeReceipt encodes the Code Mode result in roster order. It never changes
// the delivered payload or drops members to fit the receipt size limit.
func encodeCodeReceipt(id string, plan Plan, results []Result, posts int) (json.RawMessage, error) {
	members, counts, err := orderCodeResults(plan, results)
	if err != nil {
		return nil, err
	}
	status := "partial"
	switch counts["completed"] {
	case len(members):
		status = "completed"
	case 0:
		status = "failed"
	}
	raw, err := json.Marshal(codeReceipt{ID: id, Status: status, Counts: counts, BoardPosts: posts, Members: members})
	if err != nil {
		return nil, fmt.Errorf("encode swarm receipt: %w", err)
	}
	if len(raw) > codeReceiptMaxBytes {
		return nil, fmt.Errorf("swarm receipt exceeds %d bytes", codeReceiptMaxBytes)
	}
	return raw, nil
}

func orderCodeResults(plan Plan, results []Result) ([]Result, map[string]int, error) {
	total := len(plan.Members)
	if total == 0 || total > MaxMembers {
		return nil, nil, fmt.Errorf("swarm receipt requires between 1 and %d roster members", MaxMembers)
	}
	roster := make(map[string]int, total)
	for i, member := range plan.Members {
		if _, exists := roster[member.ID]; exists || member.ID == "" {
			return nil, nil, fmt.Errorf("invalid or duplicate swarm roster ID %q", member.ID)
		}
		roster[member.ID] = i
	}

	ordered := make([]Result, total)
	counts := map[string]int{"total": total}
	for _, result := range results {
		i, ok := roster[result.ID]
		if !ok {
			return nil, nil, fmt.Errorf("unknown swarm result ID %q", result.ID)
		}
		if ordered[i].ID != "" {
			return nil, nil, fmt.Errorf("duplicate swarm result ID %q", result.ID)
		}
		result.Agent = plan.Members[i].Agent
		result.Status = codeResultStatus(result)
		if result.Status == "total" {
			return nil, nil, fmt.Errorf("invalid swarm result status %q for %s", result.Status, result.ID)
		}
		ordered[i] = result
		counts[result.Status]++
	}
	for i, result := range ordered {
		if result.ID == "" {
			return nil, nil, fmt.Errorf("missing swarm result for %s", plan.Members[i].ID)
		}
	}
	return ordered, counts, nil
}

func codeResultStatus(result Result) string {
	if result.Status != "" {
		return result.Status
	}
	if result.Error != "" {
		return "not_started"
	}
	return "completed"
}
