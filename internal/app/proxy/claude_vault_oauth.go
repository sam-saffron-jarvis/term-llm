package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/nativeoauth"
)

const claudeVaultMaxBody = nativeoauth.MaxBody
const claudeVaultOAuthTimeout = 30 * time.Second

// Only an operator enrollment can exchange a code. Client-side refresh only
// reissues scoped aliases; the shared account owns upstream token rotation.
func (s *Service) claudeVaultOAuth(w http.ResponseWriter, r *http.Request, tunnel *claudeNativeTunnel, scope claudeForwardScope) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if len(r.Header.Values("Authorization")) != 0 || len(r.Trailer) != 0 {
		claudeVaultError(w, 400, "invalid_request")
		return
	}
	if !s.requestSlot(w) {
		return
	}
	defer func() { <-s.slots }()
	ctx, cancel := context.WithTimeout(r.Context(), claudeVaultOAuthTimeout)
	defer cancel()
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(claudeVaultOAuthTimeout))
	defer controller.SetReadDeadline(time.Time{})
	limit := int64(claudeVaultMaxBody)
	if s.opts.MaxBody < limit {
		limit = s.opts.MaxBody
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		claudeVaultError(w, 413, "invalid_request")
		return
	}
	provider := scope.nativeProvider()
	payload, err := nativeoauth.Parse(r.Header.Get("Content-Type"), body)
	if err != nil || !provider.validOAuthPayload(payload) {
		claudeVaultError(w, 400, "invalid_request")
		return
	}
	s.claudeSharedOAuth(w, r.WithContext(ctx), tunnel, scope, payload)
}

type nativeOAuthError struct {
	status int
	code   string
}

func (e nativeOAuthError) Error() string { return e.code }

func writeNativeOAuthError(w http.ResponseWriter, err error) {
	if e, ok := err.(nativeOAuthError); ok {
		claudeVaultError(w, e.status, e.code)
		return
	}
	claudeVaultError(w, 503, "login_required")
}

func (s *Service) exchangeNativeOAuth(ctx context.Context, provider *nativeProxyProvider, contentType string, body []byte, previous *claudeVaultRecord) (claudeVaultReply, error) {
	kind := nativeoauth.Enrollment
	if previous != nil {
		kind = nativeoauth.ClaudeRefresh
		if provider == agyProxyProvider {
			kind = nativeoauth.GoogleRefresh
		}
	}
	data, err := nativeoauth.Exchange(ctx, s.transport, kind, provider.tokenURL, contentType, body)
	if err != nil {
		if previous != nil {
			return claudeVaultReply{}, err
		}
		if e, ok := err.(nativeoauth.ExchangeError); ok && e.Status != 0 && e.Status != 200 {
			return claudeVaultReply{}, nativeOAuthError{400, "invalid_grant"}
		}
		return claudeVaultReply{}, nativeOAuthError{502, "login_required"}
	}
	reply, err := provider.parseVaultReply(data, previous)
	if err != nil {
		if previous != nil {
			return claudeVaultReply{}, nativeoauth.ExchangeError{Reason: nativeoauth.Unavailable, Status: 200}
		}
		return claudeVaultReply{}, nativeOAuthError{400, "subscription_login_required"}
	}
	return reply, nil
}

func claudeVaultError(w http.ResponseWriter, status int, code string) {
	// All arguments are static caller-owned strings, never issuer text.
	jsonReply(w, status, map[string]string{"error": code, "error_description": "Native subscription login required; sign in again."})
}

func (provider *nativeProxyProvider) parseVaultReply(data []byte, previous *claudeVaultRecord) (claudeVaultReply, error) {
	var reply claudeVaultReply
	if json.Unmarshal(data, &reply) != nil {
		return reply, errClaudeVaultLogin
	}
	// RFC 6749 refresh responses may omit these fields to retain their existing
	// values. Only encrypted, previously validated custody may supply them, never
	// client-requested scopes. Explicit empty/null values still fail validation.
	if previous != nil && previous.state == "ready" {
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) != nil {
			return reply, errClaudeVaultLogin
		}
		if _, present := fields["refresh_token"]; !present {
			reply.RefreshToken = previous.private.Refresh
		}
		if _, present := fields["scope"]; !present {
			reply.Scope = previous.private.Scope
		}
	}
	if !validClaudeVaultToken(reply.AccessToken) || !validClaudeVaultToken(reply.RefreshToken) ||
		!strings.EqualFold(reply.TokenType, "bearer") || reply.ExpiresIn <= 0 || reply.ExpiresIn > 366*24*60*60 || len(reply.Scope) > 4096 {
		return reply, errClaudeVaultLogin
	}
	reply.TokenType = "Bearer"
	if provider == agyProxyProvider {
		// Google may include an ID token and extra metadata. Neither is needed
		// by agy, and the only client-visible credentials must be placeholders.
		reply.Account, reply.Organization = nil, nil
		reply.Scope = agyNativeOAuthScopes(reply.Scope)
		return reply, nil
	}
	profile, inference := false, false
	var scopes []string
	seen := map[string]bool{}
	for _, scope := range strings.Fields(reply.Scope) {
		switch scope {
		case "org:create_api_key":
			return reply, errClaudeVaultLogin
		case "user:profile":
			profile = true
		case "user:inference":
			inference = true
		case "user:sessions:claude_code", "user:mcp_servers", "user:file_upload", "user:plugins":
		default:
			continue
		}
		if !seen[scope] {
			scopes = append(scopes, scope)
			seen[scope] = true
		}
	}
	if !profile || !inference {
		return reply, errClaudeVaultLogin
	}
	reply.Scope = strings.Join(scopes, " ")
	if err := sanitizeClaudeVaultMetadata(&reply, previous); err != nil {
		return reply, err
	}
	return reply, nil
}
func validClaudeVaultToken(token string) bool {
	if token == "" || len(token) > 16<<10 || strings.Contains(token, "tlv2-") {
		return false
	}
	for _, c := range token {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}
