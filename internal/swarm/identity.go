package swarm

import (
	"fmt"
	"strings"
)

func memberSuffix(m Member, plan Plan) string {
	if len(plan.Tools) == 0 {
		return ""
	}

	var suffix strings.Builder
	fmt.Fprintf(&suffix, "Swarm member ID: %s (agent %q); %d members total.", m.ID, m.Agent, len(plan.Members))
	for _, tool := range plan.Tools {
		switch tool.Name {
		case "board_read":
			suffix.WriteString("\nUse board_read for the roster and updates.")
		case "board_post":
			suffix.WriteString("\nUse board_post for brief coordination, not secrets or final answers. Send your final answer to the caller.")
		}
	}
	return suffix.String()
}

func announceStart(b *Board, plan Plan) {
	const (
		prefix = "Swarm roster: "
		limit  = boardMessageLimit
	)
	var roster strings.Builder
	size := len(prefix)
	for _, m := range plan.Members {
		entry := []rune(fmt.Sprintf("%s=%q", m.ID, m.Agent))
		if len(entry) > limit-len(prefix) {
			entry = append(entry[:limit-len(prefix)-1], '…')
		}
		if roster.Len() > 0 && size+2+len(entry) > limit {
			_, _ = b.Post("system", prefix+roster.String())
			roster.Reset()
			size = len(prefix)
		}
		if roster.Len() > 0 {
			roster.WriteString(", ")
			size += 2
		}
		roster.WriteString(string(entry))
		size += len(entry)
	}
	if roster.Len() > 0 {
		_, _ = b.Post("system", prefix+roster.String())
	}
}

func announceExit(b *Board, result Result) {
	status := "succeeded"
	if result.Error != "" {
		status = "failed"
	}
	_, _ = b.Post("system", fmt.Sprintf("Swarm member %s exited (%s).", result.ID, status))
}
