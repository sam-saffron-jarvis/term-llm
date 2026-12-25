package filemime

import (
	"mime"
	"strings"
)

// AcceptedFileMIMETypes is the set of exact MIME tokens supported by Responses.
func AcceptedFileMIMETypes() []string { return openAIResponsesAcceptedFileMIMETypes }

// TextLikeApplicationMIMETypes lists application/* types that can be embedded as text.
func TextLikeApplicationMIMETypes() map[string]bool { return textLikeApplicationMIMETypes }

// NormalizeMediaType lowercases a MIME type and strips optional parameters.
func NormalizeMediaType(mediaType string) string {
	mediaType = strings.TrimSpace(strings.ToLower(mediaType))
	if mediaType == "" {
		return ""
	}
	if parsed, _, err := mime.ParseMediaType(mediaType); err == nil {
		mediaType = parsed
	} else if idx := strings.IndexByte(mediaType, ';'); idx >= 0 {
		mediaType = strings.TrimSpace(mediaType[:idx])
	}
	if mediaType == "image/jpg" {
		return "image/jpeg"
	}
	return mediaType
}
