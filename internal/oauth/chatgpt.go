package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ChatGPTAuthEndpoint  = "https://auth.openai.com/oauth/authorize"
	ChatGPTTokenEndpoint = "https://auth.openai.com/oauth/token"
	// Temporary until we figure out how term-llm can get a proper client ID
	ChatGPTClientID     = "app_EMoamEEZ73f0CkXaXp7hrann"
	ChatGPTRedirectURI  = "http://localhost:1455/auth/callback"
	ChatGPTScopes       = "openid profile email offline_access"
	ChatGPTCallbackPort = 1455
)

// ErrChatGPTRefreshTokenInvalid indicates that the authorization server has
// definitively rejected a refresh token, rather than a transient refresh error.
var ErrChatGPTRefreshTokenInvalid = errors.New("ChatGPT refresh token expired or revoked")

type ChatGPTTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
}

// ChatGPTCredentials holds the OAuth tokens
type ChatGPTCredentials struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    int64  `json:"expires_at"` // Unix timestamp in seconds
	AccountID    string `json:"account_id"` // ChatGPT account ID from JWT
}

// generateCodeVerifier generates a cryptographically random PKCE code verifier
func generateCodeVerifier() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// generateCodeChallenge generates the PKCE code challenge from the verifier using S256
func generateCodeChallenge(verifier string) string {
	hash := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(hash[:])
}

// generateState generates a random state parameter for CSRF protection
func generateState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}
	return fmt.Sprintf("%x", b), nil
}

// buildAuthorizationURL builds the OAuth authorization URL
func buildAuthorizationURL(codeChallenge, state string) string {
	params := url.Values{
		"client_id":                 {ChatGPTClientID},
		"redirect_uri":              {ChatGPTRedirectURI},
		"scope":                     {ChatGPTScopes},
		"code_challenge":            {codeChallenge},
		"code_challenge_method":     {"S256"},
		"response_type":             {"code"},
		"state":                     {state},
		"codex_cli_simplified_flow": {"true"},
		"originator":                {"term-llm"},
	}
	return ChatGPTAuthEndpoint + "?" + params.Encode()
}

// OpenBrowser opens a URL in the user's default browser.
func OpenBrowser(url string) error { return openBrowser(url) }

// openBrowser opens a URL in the default browser
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}
	return cmd.Start()
}

// exchangeCodeForTokens exchanges the authorization code for tokens
func exchangeCodeForTokens(ctx context.Context, code, codeVerifier string) (*ChatGPTTokenResponse, error) {
	data := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {ChatGPTClientID},
		"code":          {code},
		"redirect_uri":  {ChatGPTRedirectURI},
		"code_verifier": {codeVerifier},
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", ChatGPTTokenEndpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		json.NewDecoder(resp.Body).Decode(&errResp)
		if errResp.ErrorDescription != "" {
			return nil, fmt.Errorf("token exchange failed: %s - %s", errResp.Error, errResp.ErrorDescription)
		}
		return nil, fmt.Errorf("token exchange failed: %s", resp.Status)
	}

	var tokenResp ChatGPTTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return nil, fmt.Errorf("failed to decode token response: %w", err)
	}

	return &tokenResp, nil
}

// parseChatGPTRefreshError extracts an error code and description from a token
// endpoint error body. It accepts both the RFC 6749 shape
// ({"error":"invalid_grant","error_description":"..."}) and the OpenAI API
// shape ({"error":{"code":"token_expired","message":"...","type":"..."}}).
func parseChatGPTRefreshError(body []byte) (code, desc string) {
	var raw struct {
		Error            json.RawMessage `json:"error"`
		ErrorDescription string          `json:"error_description"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", ""
	}
	desc = raw.ErrorDescription
	var s string
	if err := json.Unmarshal(raw.Error, &s); err == nil {
		return s, desc
	}
	var obj struct {
		Code    string `json:"code"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw.Error, &obj); err == nil {
		code = obj.Code
		if code == "" {
			code = obj.Type
		}
		if desc == "" {
			desc = obj.Message
		}
	}
	return code, desc
}

// isChatGPTRefreshTokenRejected reports whether a refresh failure is a
// definitive rejection of the refresh token (re-auth required) rather than a
// transient error.
func isChatGPTRefreshTokenRejected(status int, code, desc string) bool {
	switch code {
	case "invalid_grant", "token_expired", "refresh_token_expired",
		"refresh_token_reused", "refresh_token_invalidated", "invalid_token":
		return true
	}
	if strings.Contains(strings.ToLower(desc), "revoked") {
		return true
	}
	// A 401 from the token endpoint means the refresh token itself was not
	// accepted; retrying will not help.
	return status == http.StatusUnauthorized
}

// RefreshToken refreshes an expired access token
func RefreshToken(refreshToken string) (*ChatGPTTokenResponse, error) {
	data := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {ChatGPTClientID},
		"refresh_token": {refreshToken},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", ChatGPTTokenEndpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token refresh request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		code, desc := parseChatGPTRefreshError(body)
		if isChatGPTRefreshTokenRejected(resp.StatusCode, code, desc) {
			return nil, fmt.Errorf("%w: please re-authenticate", ErrChatGPTRefreshTokenInvalid)
		}
		if desc != "" {
			return nil, fmt.Errorf("token refresh failed: %s - %s", code, desc)
		}
		return nil, fmt.Errorf("token refresh failed: %s", resp.Status)
	}

	var tokenResp ChatGPTTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return nil, fmt.Errorf("failed to decode token response: %w", err)
	}

	return &tokenResp, nil
}

// extractAccountIDFromJWT extracts the ChatGPT account ID from a JWT token
func extractAccountIDFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}

	// Decode the payload (middle part)
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// Try standard base64 with padding
		payload, err = base64.StdEncoding.DecodeString(parts[1])
		if err != nil {
			return ""
		}
	}

	var claims struct {
		ChatGPTAccountID string `json:"chatgpt_account_id"`
		Auth             *struct {
			ChatGPTAccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
		Organizations []struct {
			ID string `json:"id"`
		} `json:"organizations"`
	}

	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}

	// Check multiple locations for account ID
	if claims.ChatGPTAccountID != "" {
		return claims.ChatGPTAccountID
	}
	if claims.Auth != nil && claims.Auth.ChatGPTAccountID != "" {
		return claims.Auth.ChatGPTAccountID
	}
	if len(claims.Organizations) > 0 {
		return claims.Organizations[0].ID
	}

	return ""
}

// ErrChatGPTCallbackUnavailable indicates the local OAuth port could not be bound.
var ErrChatGPTCallbackUnavailable = errors.New("ChatGPT OAuth callback listener unavailable")

// ErrChatGPTAccessDenied indicates the user denied browser authorization.
var ErrChatGPTAccessDenied = errors.New("ChatGPT authorization was denied")

// AuthenticateChatGPT runs the browser OAuth flow for a terminal user.
func AuthenticateChatGPT(ctx context.Context) (*ChatGPTCredentials, error) {
	return AuthenticateChatGPTWithBrowser(ctx, func(authURL string) error {
		fmt.Printf("\nIf your browser does not open automatically, visit this URL to sign in:\n\n  %s\n\n", authURL)
		if err := openBrowser(authURL); err != nil {
			fmt.Printf("(Could not launch browser automatically: %v)\n", err)
		}
		return nil
	})
}

// AuthenticateChatGPTWithBrowser hands off the authorization URL only after the
// loopback listener is ready. The recipient is responsible for opening it.
func AuthenticateChatGPTWithBrowser(ctx context.Context, ready func(string) error) (*ChatGPTCredentials, error) {
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(ChatGPTCallbackPort)))
	if err != nil {
		return nil, fmt.Errorf("%w on port %d: %w", ErrChatGPTCallbackUnavailable, ChatGPTCallbackPort, err)
	}
	return authenticateChatGPTWithListener(ctx, listener, ready)
}

func authenticateChatGPTWithListener(ctx context.Context, listener net.Listener, ready func(string) error) (*ChatGPTCredentials, error) {
	defer listener.Close()
	codeVerifier, err := generateCodeVerifier()
	if err != nil {
		return nil, fmt.Errorf("failed to generate code verifier: %w", err)
	}
	state, err := generateState()
	if err != nil {
		return nil, fmt.Errorf("failed to generate state: %w", err)
	}
	authURL := buildAuthorizationURL(generateCodeChallenge(codeVerifier), state)
	code, err := waitForChatGPTCallback(ctx, listener, state, authURL, ready)
	if err != nil {
		return nil, err
	}
	tokenResp, err := exchangeCodeForTokens(ctx, code, codeVerifier)
	if err != nil {
		return nil, err
	}
	return chatGPTCredentialsFromToken(tokenResp), nil
}

func chatGPTCredentialsFromToken(tokenResp *ChatGPTTokenResponse) *ChatGPTCredentials {
	accountID := ""
	if tokenResp.IDToken != "" {
		accountID = extractAccountIDFromJWT(tokenResp.IDToken)
	}
	if accountID == "" && tokenResp.AccessToken != "" {
		accountID = extractAccountIDFromJWT(tokenResp.AccessToken)
	}
	return &ChatGPTCredentials{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		ExpiresAt:    time.Now().Unix() + int64(tokenResp.ExpiresIn),
		AccountID:    accountID,
	}
}

type chatGPTCallback struct {
	code string
	err  error
}

func waitForChatGPTCallback(ctx context.Context, listener net.Listener, state, authURL string, ready func(string) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	callbacks := make(chan chatGPTCallback, 1)
	var once sync.Once
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			result := handleChatGPTCallback(w, r, state)
			if result.code != "" || result.err != nil {
				once.Do(func() { callbacks <- result })
			}
		}),
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	defer server.Close()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := ready(authURL); err != nil {
		return "", err
	}
	select {
	case result := <-callbacks:
		// Let the handler flush its response before closing the connection.
		shutdown, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
		return result.code, result.err
	case err := <-serveDone:
		return "", fmt.Errorf("callback server error: %w", err)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func handleChatGPTCallback(w http.ResponseWriter, r *http.Request, state string) chatGPTCallback {
	if r.URL.Path != "/auth/callback" || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return chatGPTCallback{}
	}
	query := r.URL.Query()
	if query.Get("state") != state {
		http.Error(w, "Invalid state parameter", http.StatusBadRequest)
		return chatGPTCallback{} // Unrelated local requests cannot abort sign-in.
	}
	if code := query.Get("error"); code != "" {
		http.Error(w, "Authorization failed", http.StatusBadRequest)
		if code == "access_denied" {
			return chatGPTCallback{err: ErrChatGPTAccessDenied}
		}
		return chatGPTCallback{err: errors.New("ChatGPT browser authorization failed")}
	}
	code := query.Get("code")
	if code == "" {
		http.Error(w, "No code received", http.StatusBadRequest)
		return chatGPTCallback{err: errors.New("no authorization code received")}
	}
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(`<!DOCTYPE html>
<html>
<head><title>Authentication Successful</title></head>
<body style="font-family: system-ui; text-align: center; padding: 50px;">
<h1>Authentication Successful!</h1>
<p>You can close this window and return to term-llm.</p>
</body>
</html>`))
	return chatGPTCallback{code: code}
}
