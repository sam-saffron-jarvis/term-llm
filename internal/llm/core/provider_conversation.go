package core

import "slices"

// ProviderConversation separates durable conversation identity from generated,
// request-only context. Messages has the same provider-safety and image
// transformations as Request.Messages, but only what the host saved. Native-session
// providers can validate a stable prefix without mistaking a regenerated roster
// for an edit to historical instructions, and send Unsent messages after it.
// Other providers use Request.Messages, where context stays before the user
// message it was first sent with.
type ProviderConversation struct {
	Messages []Message
	// TurnContext is what native sessions hear again with every message, because
	// they shorten their own history without telling us what is left.
	TurnContext []Message
	// CanCondense lets a provider return HistoryTooLargeError instead of
	// replaying an oversized history; the engine shortens it and retries.
	CanCondense bool
	// Earlier returns what the first n messages may have been for native state
	// saved when Messages still included request-only context.
	Earlier func(n int) [][]Message
}

// RequestOnlyText returns a message that the model gets but the host never saves.
func RequestOnlyText(role Role, text string) Message {
	return Message{Role: role, Parts: []Part{{Type: PartText, Text: text}}, RequestOnly: true}
}

// IsPrompt reports whether message is a saved user message.
func IsPrompt(message Message) bool { return message.Role == RoleUser && !message.RequestOnly }

// SavedMessages returns messages without the request-only ones.
func SavedMessages(messages []Message) []Message {
	requestOnly := func(message Message) bool { return message.RequestOnly }
	if !slices.ContainsFunc(messages, requestOnly) {
		return messages
	}
	return slices.DeleteFunc(slices.Clone(messages), requestOnly)
}

// SentMessages describes a request for a later Unsent: how many saved messages
// it had, and the PromptIDs of the request-only ones after the last of them.
func SentMessages(messages []Message) (saved int, trailing []string) {
	trailing = []string{}
	for _, message := range messages {
		if message.RequestOnly {
			trailing = append(trailing, PromptID(message))
		} else {
			saved, trailing = saved+1, trailing[:0]
		}
	}
	return saved, trailing
}

// Unsent returns the messages a native session hasn't had yet, with
// request-only context in place.
func Unsent(messages []Message, saved int, trailing []string) []Message {
	for i, message := range messages {
		switch {
		case !message.RequestOnly && saved > 0:
			saved--
		case message.RequestOnly && (saved > 0 || slices.Contains(trailing, PromptID(message))):
		default:
			return messages[i:]
		}
	}
	return nil
}

// LatestPrompt returns messages from the latest saved user message on, or all
// of them when there is none.
func LatestPrompt(messages []Message) []Message {
	for i, message := range slices.Backward(messages) {
		if IsPrompt(message) {
			return messages[i:]
		}
	}
	return messages
}

// WithTurnContext inserts request-only policy before the latest user message,
// never after a trailing tool result, unless messages already have it. It does
// not mutate either input slice. Without a user message, context precedes the
// entire conversation.
func WithTurnContext(messages, turnContext []Message) []Message {
	var missing []Message
	for _, context := range turnContext {
		context.RequestOnly = true
		if !slices.ContainsFunc(messages, func(message Message) bool {
			return message.RequestOnly && MessageText(message) == MessageText(context)
		}) {
			missing = append(missing, context)
		}
	}
	if len(missing) == 0 {
		return messages
	}
	index := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == RoleUser {
			index = i
			break
		}
	}
	return slices.Insert(slices.Clip(messages), index, missing...)
}
