package serve

import (
	"github.com/term-llm/term-llm/internal/codemode/presentation"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

func (s *serveServer) toolContentPartsPayload(parts []core.ToolContentPart) []map[string]any {
	return presentation.ContentPartsPayload(parts, func(item core.ToolContentPart) (string, bool) {
		url, _ := s.sessionMessageImageURL(uploadstore.ToolImagePart(item))
		return url, url != ""
	})
}
