package wire

import (
	json "encoding/json/v2"
	"errors"
	"net/http"

	"github.com/term-llm/term-llm/internal/linkeddevices"
)

// DecodeOwnerPost admits an owner Web API call: not a linked device, a JSON
// POST (never a cross-origin form) and exactly one object of at most limit
// bytes without unknown members. Otherwise it writes the error and returns false.
func DecodeOwnerPost(w http.ResponseWriter, r *http.Request, limit int64, dst any, what string) bool {
	w.Header().Set("Cache-Control", "private, no-store")
	if _, linked := linkeddevices.DeviceFromRequest(r); linked {
		WriteOpenAIError(w, http.StatusForbidden, "permission_error", what+" requires owner access")
		return false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request", what+" requires POST")
		return false
	}
	if err := RequireJSONContentType(r); err != nil {
		WriteOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request", err.Error())
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	defer r.Body.Close()
	if err := json.UnmarshalRead(r.Body, dst, json.RejectUnknownMembers(true)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			WriteOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request", what+" request is too large")
		} else {
			WriteOpenAIError(w, http.StatusBadRequest, "invalid_request", "expected one valid "+what+" request object")
		}
		return false
	}
	return true
}

// WriteLiteralJSON writes a 200 response without steering projection, so
// map keys such as file paths stay literal.
func WriteLiteralJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, payload)
}
