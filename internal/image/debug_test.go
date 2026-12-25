package image

import (
	"bytes"
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestDebugProviderGeneratesDeterministicImages(t *testing.T) {
	provider := NewDebugProvider(0)
	first, err := provider.Generate(context.Background(), GenerateRequest{Prompt: "robot cat"})
	must.NoErr(t, err, "first generate")
	second, err := provider.Generate(context.Background(), GenerateRequest{Prompt: "robot cat"})
	must.NoErr(t, err, "second generate")
	third, err := provider.Generate(context.Background(), GenerateRequest{Prompt: "different prompt"})
	must.NoErr(t, err, "third generate")

	if first.MimeType != "image/png" {
		t.Fatalf("MimeType = %q, want image/png", first.MimeType)
	}
	if !bytes.Equal(first.Data, second.Data) {
		t.Fatal("same prompt generated different image bytes")
	}
	if bytes.Equal(first.Data, third.Data) {
		t.Fatal("different prompts generated identical image bytes")
	}
	if !bytes.HasPrefix(first.Data, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatal("debug provider did not return PNG bytes")
	}
}
