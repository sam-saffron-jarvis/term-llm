package responses

import (
	"bytes"
	"encoding/json"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"testing"
)

func TestAuthorRequestBuilderByteIdentical(t *testing.T) {
	messages := []core.Message{core.UserText("hello"), core.AssistantText("world"), core.UserText("next")}
	encode := func() []byte {
		system, wire := buildResponsesInputWithInstructions(messages, responsesInputOptions{})
		b, err := json.Marshal([]any{system, wire})
		must.NoErr(t, err)
		return b
	}
	plain := encode()
	for i := range messages {
		messages[i].AuthorID = "AUTHOR_CANARY"
	}
	attributed := encode()
	if !bytes.Equal(plain, attributed) {
		t.Fatalf("author changed wire request: %s vs %s", plain, attributed)
	}
}
