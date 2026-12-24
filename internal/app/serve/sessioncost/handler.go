package sessioncost

import (
	"log"
	"net/http"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/session"
)

// Handle serves GET /v1/sessions/{id}/cost.
func Handle(w http.ResponseWriter, r *http.Request, store session.Store, sessionID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	report, ok, err := Load(r.Context(), store, sessionID, r.URL.Query().Get("agents") == "1")
	switch {
	case err != nil:
		log.Printf("[serve] session cost unavailable for %s: %v", sessionID, err)
		wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to read session cost")
	case !ok:
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session cost is not recorded")
	default:
		w.Header().Set("Cache-Control", "no-store")
		wire.WriteJSON(w, http.StatusOK, report)
	}
}
