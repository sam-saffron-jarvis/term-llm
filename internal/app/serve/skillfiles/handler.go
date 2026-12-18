package skillfiles

import (
	"errors"
	"io/fs"
	"net/http"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/filebundle"
)

// Bundles can carry binary assets; JSON base64 needs room.
const maxRequestBytes = 50 << 20

// Handler serves the owner skill files API. Skill registries discard parsed
// skills after every save, so catalogs, activations and new chats see changes
// without a restart, while running turns and skill runs are left alone.
func Handler(cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if !wire.DecodeOwnerPost(w, r, maxRequestBytes, &req, "skill files") {
			return
		}
		result, err := req.Apply(cfg)
		if err != nil {
			wire.WriteOpenAIError(w, errorStatus(err), "skill_files", err.Error())
			return
		}
		wire.WriteLiteralJSON(w, result)
	}
}

func errorStatus(err error) int {
	switch {
	case errors.Is(err, filebundle.ErrInvalid):
		return http.StatusBadRequest
	// Read-only is a conflict with the skill's source, not an auth failure:
	// the Web client treats 403 as a request to sign in again.
	case errors.Is(err, filebundle.ErrConflict), errors.Is(err, filebundle.ErrReadOnly):
		return http.StatusConflict
	case errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}
