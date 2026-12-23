package engine

import (
	"slices"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// earlierPrefixes returns what the first n messages of a conversation may have
// been before 2026-12-23. Native sessions saved until then counted request-only
// context as part of the transcript: the instructions of mentioned skills, which
// messages still have, and the shared terminal's instructions, the plan and its
// guidance. Those came after the leading instructions or, right after a
// compaction, before the latest user message; a compaction also dropped the
// skills. Not recognizing them would replay the whole conversation after an
// upgrade. Remove this once those sessions are no longer worth resuming.
func earlierPrefixes(messages []core.Message, current core.TurnContext, n int) [][]core.Message {
	plans := []string{"", current.PlanGuidance, current.Plan}
	if current.Plan != "" && current.PlanGuidance != "" {
		plans = append(plans, current.Plan+"\n\n"+current.PlanGuidance)
	}
	var prefixes [][]core.Message
	for _, plan := range plans {
		for _, terminal := range slices.Compact([]string{"", current.Terminal}) {
			var added []core.Message
			for _, text := range []string{terminal, plan} {
				if text != "" {
					added = append(added, core.RequestOnlyText(core.RoleDeveloper, text))
				}
			}
			end := n - len(added)
			for _, messages := range [][]core.Message{messages, core.SavedMessages(messages)} {
				if end < 1 || end > len(messages) {
					continue
				}
				top := slices.IndexFunc(messages[:end], func(message core.Message) bool {
					return message.Role != core.RoleSystem && message.Role != core.RoleDeveloper
				})
				latest := end - 1
				for latest > 0 && messages[latest].Role != core.RoleUser {
					latest--
				}
				for _, i := range []int{max(top, 0), latest} {
					prefixes = append(prefixes, slices.Insert(slices.Clone(messages[:end]), i, added...))
				}
			}
		}
	}
	return prefixes
}
