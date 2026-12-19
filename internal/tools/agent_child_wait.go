package tools

import (
	"context"

	"github.com/term-llm/term-llm/internal/tools/agentprogress"
)

// WaitForChildProgress waits until any local direct child finishes or no direct
// child remains. It lets a child host evaluate eager/watch wakes while an
// unrelated sibling is still running; settled reports that no child remains.
func (t *SpawnAgentTool) WaitForChildProgress(ctx context.Context, parent string) (bool, error) {
	if t == nil || t.manager == nil {
		return true, nil
	}
	return agentprogress.Wait(ctx, func() ([]<-chan struct{}, bool, error) {
		var active []*agentEntry
		processAgentEntries.Range(func(_, value any) bool {
			e := value.(*agentEntry)
			e.manager.mu.Lock()
			if e.record.ParentSessionID == parent {
				select {
				case <-e.done:
				default:
					active = append(active, e)
				}
			}
			e.manager.mu.Unlock()
			return true
		})
		if len(active) > 0 {
			dones := make([]<-chan struct{}, 0, len(active))
			for _, e := range active {
				dones = append(dones, e.done)
			}
			return dones, false, nil
		}
		records, err := t.manager.snapshot(ctx, parent)
		if err != nil {
			return nil, false, err
		}
		outstanding := false
		for _, record := range records {
			if !agentTerminal(record.Status) {
				outstanding = true
				break
			}
		}
		return nil, !outstanding, nil
	})
}
