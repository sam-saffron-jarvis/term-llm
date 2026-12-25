package ui

import (
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRenderMarkdownWithError_ZeroWidth_DoesNotError(t *testing.T) {
	must.NoErr(t, must.ErrOf(RenderMarkdownWithError("# title", 0)), "RenderMarkdownWithError must not fail for zero width")
}

func TestRenderMarkdownWithOptionsError_ZeroWidth_DoesNotError(t *testing.T) {
	must.NoErr(t, must.ErrOf(RenderMarkdownWithOptionsError("# title", 0, MarkdownRenderOptions{
		WrapOffset:         2,
		NormalizeTabs:      true,
		NormalizeNewlines:  false,
		EnsureTrailingLine: true,
	})), "RenderMarkdownWithOptionsError must not fail for zero width")
}
