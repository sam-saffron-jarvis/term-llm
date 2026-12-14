package nativeoauth

import "net/http"

// Failure is a fixed public category, never issuer text or a transport error.
type Failure string

const (
	Network     Failure = "network"
	Throttled   Failure = "rate_limited"
	Unavailable Failure = "issuer_unavailable"
)

func (f Failure) Error() string { return string(f) }
func TransientStatus(status int) Failure {
	switch {
	case status == http.StatusTooManyRequests:
		return Throttled
	case status == http.StatusRequestTimeout || status >= 500 && status < 600:
		return Unavailable
	default:
		return ""
	}
}
