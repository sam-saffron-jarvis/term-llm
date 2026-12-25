package anthropic

import (
	"net/http"
	"net/url"
)

// Test-only seams for external tests in package anthropic_test.

var (
	DrainGoldenStreamForTest         = drainGoldenStream
	GoldenAssistantFromEventsForTest = goldenAssistantFromEvents
)

func NewGoldenRedirectTransportForTest(target *url.URL, base http.RoundTripper) http.RoundTripper {
	return goldenRedirectTransport{target: target, base: base}
}
