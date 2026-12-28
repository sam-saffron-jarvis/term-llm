package core

import (
	"slices"
	"strings"
)

// SwarmMessageProvenance identifies board posts delivered into a swarm member's
// conversation because they name that member.
type SwarmMessageProvenance struct {
	To    string             `json:"to"`
	Posts []SwarmMessagePost `json:"posts"`
}

// SwarmMessagePost is one delivered board post.
type SwarmMessagePost struct {
	ID   int    `json:"id"`
	From string `json:"from"`
	Text string `json:"text"`
}

// SwarmMessageText creates a provider-visible user-role message carrying board
// posts. The marker is persisted for display and removed before the text is
// sent to providers.
func SwarmMessageText(text string, info SwarmMessageProvenance) Message {
	return Message{Role: RoleUser, Parts: []Part{
		{Type: PartSwarmMessage, SwarmMessage: &info},
		{Type: PartText, Text: text},
	}}
}

// SwarmMessageOf returns the swarm provenance carried by parts.
func SwarmMessageOf(parts []Part) (*SwarmMessageProvenance, bool) {
	for _, part := range parts {
		if part.Type == PartSwarmMessage && part.SwarmMessage != nil {
			return part.SwarmMessage, true
		}
	}
	return nil, false
}

// SwarmMessageSummary renders delivered posts for plain-text transcripts.
func SwarmMessageSummary(parts []Part) string {
	info, ok := SwarmMessageOf(parts)
	if !ok {
		return ""
	}
	var senders, lines []string
	for _, post := range info.Posts {
		if !slices.Contains(senders, post.From) {
			senders = append(senders, post.From)
		}
		lines = append(lines, post.From+": "+post.Text)
	}
	return "Swarm message from " + strings.Join(senders, ", ") + "\n" + strings.Join(lines, "\n")
}
