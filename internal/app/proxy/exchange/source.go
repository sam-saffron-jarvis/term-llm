package exchange

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const grant = "urn:ietf:params:oauth:grant-type:jwt-bearer"

// Status contains only public metadata, never assertions or token response text.
type Status struct {
	Issuer    string `json:"issuer"`
	Cached    bool   `json:"cached"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	LastError string `json:"last_error,omitempty"`
}

type token struct {
	value           string
	expiry, refresh time.Time
}

type Source struct {
	config                   Config
	issuer, kid, fingerprint string
	key                      *rsa.PrivateKey
	refreshCred              *refreshCredential
	client                   *http.Client
	mu                       sync.Mutex
	cached                   token
	pending                  chan struct{}
	lastErr                  error
	retry, lastRejection     time.Time
}

func (s *Source) ready() bool { return s.key != nil || s.refreshCred != nil }

func newClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Colab reports whether a real, pinned Google+Colab refresh credential is available.
func (s *Source) Colab() bool {
	return s.refreshCred != nil && s.config.TokenURL == googleTokenURL && s.config.AllowedOrigin == colabAllowedOrigin
}
func (s *Source) Fingerprint() string   { return s.fingerprint }
func (s *Source) AllowedOrigin() string { return s.config.AllowedOrigin }
func (s *Source) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := Status{Issuer: s.issuer, Cached: time.Now().Before(s.cached.expiry)}
	if status.Cached {
		status.ExpiresAt = s.cached.expiry.Unix()
	}
	if s.lastErr != nil {
		status.LastError = s.lastErr.Error()
	}
	return status
}

// Invalidate evicts only the token rejected upstream, not a newer replacement.
func (s *Source) Invalidate(value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if value != "" && s.cached.value == value {
		s.cached = token{}
		// Permit immediate recovery from one rejected token but bound repeated
		// exchanges if the API returns 401 even for fresh credentials.
		now := time.Now()
		if now.Sub(s.lastRejection) < 5*time.Second {
			s.lastErr = errors.New("upstream repeatedly rejected issued tokens; retry shortly")
			s.retry = now.Add(5 * time.Second)
		}
		s.lastRejection = now
	}
}

// Token shares a bounded mint across callers. Cancellation only stops the waiting caller.
func (s *Source) Token(ctx context.Context) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		s.mu.Lock()
		now := time.Now()
		if now.Before(s.cached.refresh) || (now.Before(s.retry) && now.Before(s.cached.expiry)) {
			v := s.cached.value
			s.mu.Unlock()
			return v, nil
		}
		if !s.ready() || now.Before(s.retry) {
			err := s.lastErr
			s.mu.Unlock()
			return "", err
		}
		if s.pending == nil {
			s.pending = make(chan struct{})
			go s.refresh()
		}
		ready := s.pending
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ready:
		}
	}
}
func (s *Source) refresh() {
	t, err := s.mint(context.Background())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastErr = err
	if err != nil {
		s.retry = time.Now().Add(5 * time.Second)
	} else {
		s.cached = t
		s.retry = time.Time{}
	}
	close(s.pending)
	s.pending = nil
}

// Test submits a fresh assertion and discards the response credential.
func (s *Source) Test(ctx context.Context) error { _, err := s.mint(ctx); return err }

func (s *Source) assertion(now time.Time) (string, error) {
	header := map[string]string{"typ": "JWT", "alg": "RS256"}
	if s.kid != "" {
		header["kid"] = s.kid
	}
	claims := map[string]any{"iss": s.issuer, "aud": s.config.Claims.Audience, "iat": now.Unix(), "exp": now.Unix() + int64(s.config.AssertionLifetimeSeconds)}
	if v := s.config.Claims.Subject; v != "" {
		claims["sub"] = v
	}
	if v := s.config.Claims.Scope; v != "" {
		claims["scope"] = v
	}
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	msg := encode(h) + "." + encode(c)
	hash := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, hash[:])
	if err != nil {
		return "", err
	}
	return msg + "." + encode(sig), nil
}

func (s *Source) mint(ctx context.Context) (token, error) {
	if !s.ready() {
		return token{}, ErrUnavailable
	}
	start := time.Now()
	form, expectedRefresh, err := s.mintForm(start)
	if err != nil {
		return token{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.config.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return token{}, errors.New("invalid token endpoint")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return token{}, errors.New("token endpoint unavailable; check HTTPS connectivity")
	}
	defer resp.Body.Close()
	const maxResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return token{}, errors.New("could not read bounded token response")
	}
	if resp.StatusCode != http.StatusOK {
		return token{}, endpointError(resp.StatusCode, body)
	}
	return parseToken(body, start, expectedRefresh)
}

func (s *Source) mintForm(start time.Time) (url.Values, string, error) {
	if s.refreshCred != nil {
		form := url.Values{
			"grant_type":    {refreshGrant},
			"refresh_token": {s.refreshCred.refreshToken},
			"client_id":     {s.refreshCred.clientID},
		}
		if s.refreshCred.clientSecret != "" {
			form.Set("client_secret", s.refreshCred.clientSecret)
		}
		if s.config.Scope != "" {
			form.Set("scope", s.config.Scope)
		}
		return form, s.refreshCred.refreshToken, nil
	}
	jwt, err := s.assertion(start)
	if err != nil {
		return nil, "", errors.New("could not sign JWT assertion")
	}
	form := url.Values{"grant_type": {grant}, "assertion": {jwt}}
	if s.config.Scope != "" {
		form.Set("scope", s.config.Scope)
	}
	return form, "", nil
}
func endpointError(code int, body []byte) error {
	var reply struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &reply)
	switch reply.Error {
	case "invalid_grant", "invalid_request", "unauthorized_client", "invalid_client", "invalid_scope", "unsupported_grant_type":
		return fmt.Errorf("token endpoint: HTTP %d (%s)", code, reply.Error)
	}
	return fmt.Errorf("token endpoint: HTTP %d", code)
}
func parseToken(body []byte, start time.Time, expectedRefresh string) (token, error) {
	var out struct {
		Access  string `json:"access_token"`
		Type    string `json:"token_type"`
		Expires *int64 `json:"expires_in"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(body, &out) != nil || !strings.EqualFold(out.Type, "Bearer") || !safeText(out.Access, 16<<10) || strings.IndexFunc(out.Access, func(r rune) bool { return r <= 32 || r > 126 }) >= 0 {
		return token{}, errors.New("invalid bearer token response")
	}
	if expectedRefresh != "" && out.Refresh != "" && out.Refresh != expectedRefresh {
		return token{}, errors.New("token endpoint returned a rotated refresh token; rotating refresh tokens are not supported")
	}
	// An omitted expiry is never an indefinite lease. Refresh long leases at least hourly.
	seconds := int64(300)
	if out.Expires != nil {
		seconds = min(*out.Expires, 3600)
	}
	if seconds < 1 {
		return token{}, errors.New("invalid token lifetime")
	}
	ttl := time.Duration(seconds) * time.Second
	expiry := start.Add(ttl)
	refresh := expiry.Add(-min(30*time.Second, ttl/10))
	if !time.Now().Before(refresh) {
		return token{}, errors.New("expired token response")
	}
	return token{out.Access, expiry, refresh}, nil
}
