package serve

import (
	"errors"
	"io/fs"
	"net/http"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/app/serve/agentcatalog"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
)

const maxAgentFilesRequest = 50 << 20

// Agent files and preferences share the same owner-only JSON boundary.
func (s *serveServer) handleAgentFiles(w http.ResponseWriter, r *http.Request) {
	var req agentcatalog.FilesRequest
	if !wire.DecodeOwnerPost(w, r, maxAgentFilesRequest, &req, "agent files") {
		return
	}
	result, err := req.Apply(s.currentConfig())
	if err != nil {
		writeOpenAIError(w, agentFilesErrorStatus(err), "agent_files", err.Error())
		return
	}
	if saved, ok := result.(agents.AgentFilesSaved); ok {
		s.agentFilesChanged(saved)
	}
	wire.WriteLiteralJSON(w, result)
}

func agentFilesErrorStatus(err error) int {
	switch {
	case errors.Is(err, agents.ErrInvalidAgentFile):
		return http.StatusBadRequest
	case errors.Is(err, agents.ErrAgentFileConflict):
		return http.StatusConflict
	case errors.Is(err, agents.ErrAgentFilesReadOnly):
		return http.StatusForbidden
	case errors.Is(err, agents.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}
