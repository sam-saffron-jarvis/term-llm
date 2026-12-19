package nativeusage

import (
	"net/http"
	"strings"
)

// StaticKey recognizes only credentials installed on an exact quota-capable vendor API.
func StaticKey(origin, root string, headers http.Header) (kind, key string) {
	switch origin {
	case "https://opencode.ai:443":
		switch root {
		case "/zen/go/v1":
			key = bearer(headers)
		case "/zen/go":
			key = headers.Get("X-Api-Key")
		case "/inference/go/v1":
			key = headers.Get("X-Goog-Api-Key")
		}
		return "opencode-go", strings.TrimSpace(key)
	case "https://openrouter.ai:443":
		if root == "/api/v1" {
			return "openrouter", bearer(headers)
		}
	}
	return "", ""
}

func bearer(headers http.Header) string {
	scheme, secret, ok := strings.Cut(headers.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(secret)
}
