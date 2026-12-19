package exchange

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	TypeJWTBearer      = "oauth2_jwt_bearer"
	TypeRefreshToken   = "oauth2_refresh_token"
	refreshGrant       = "refresh_token"
	googleTokenURL     = "https://oauth2.googleapis.com/token"
	colabAllowedOrigin = "https://colab.research.google.com"
)

type refreshCredential struct {
	clientID      string
	clientSecret  string
	refreshToken  string
	tokenURL      string
	allowedOrigin string
}

func (c refreshCredential) digest() string {
	h := sha256.New()
	for _, field := range []string{c.clientID, c.clientSecret, c.refreshToken} {
		fmt.Fprintf(h, "%d:%s\x00", len(field), field)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func parseRefreshFields(fields map[string]json.RawMessage) (*refreshCredential, bool, error) {
	rawRefresh, hasRefresh := fields["refresh_token"]
	if !hasRefresh {
		return nil, false, nil
	}
	var refreshToken string
	if json.Unmarshal(rawRefresh, &refreshToken) != nil || !safeTokenValue(refreshToken, 4096) {
		return nil, true, errors.New("expected a valid refresh_token string")
	}
	rawClientID, hasClientID := fields["client_id"]
	var clientID string
	if !hasClientID || json.Unmarshal(rawClientID, &clientID) != nil || !safeText(clientID, 512) {
		return nil, true, errors.New("OAuth refresh secret requires a valid client_id")
	}
	var clientSecret string
	if rawSecret, ok := fields["client_secret"]; ok && string(rawSecret) != "null" {
		if json.Unmarshal(rawSecret, &clientSecret) != nil {
			return nil, true, errors.New("OAuth refresh secret client_secret must be a string")
		}
		if clientSecret != "" && !safeTokenValue(clientSecret, 4096) {
			return nil, true, errors.New("OAuth refresh secret has an invalid client_secret")
		}
	}
	if rawType, ok := fields["type"]; ok && string(rawType) != "null" {
		var kind string
		if json.Unmarshal(rawType, &kind) != nil || (kind != "" && kind != "authorized_user") {
			return nil, true, errors.New("OAuth refresh secret type must be authorized_user")
		}
	}
	tokenURL, allowedOrigin, err := parseRefreshPins(fields)
	if err != nil {
		return nil, true, err
	}
	return &refreshCredential{
		clientID:      clientID,
		clientSecret:  clientSecret,
		refreshToken:  refreshToken,
		tokenURL:      tokenURL,
		allowedOrigin: allowedOrigin,
	}, true, nil
}

func parseRefreshPins(fields map[string]json.RawMessage) (string, string, error) {
	rawTokenURL, hasTokenURL := fields["token_url"]
	rawOrigin, hasOrigin := fields["allowed_origin"]
	// Legacy authorized-user files are Colab-only. Never derive trust from token_uri.
	if !hasTokenURL && !hasOrigin {
		return googleTokenURL, colabAllowedOrigin, nil
	}
	if hasTokenURL != hasOrigin {
		return "", "", errors.New("OAuth refresh secret must pin both token_url and allowed_origin, or neither")
	}
	var tokenURL, allowedOrigin string
	if json.Unmarshal(rawTokenURL, &tokenURL) != nil || !validateURL(tokenURL, false) {
		return "", "", errors.New("OAuth refresh secret token_url must be an HTTPS URL without user info, query or fragment")
	}
	if json.Unmarshal(rawOrigin, &allowedOrigin) != nil || !validateURL(allowedOrigin, true) {
		return "", "", errors.New("OAuth refresh secret allowed_origin must be an HTTPS origin without path, user info, query or fragment")
	}
	return tokenURL, allowedOrigin, nil
}

func safeTokenValue(v string, limit int) bool {
	if !safeText(v, limit) || strings.Contains(v, "-----BEGIN") {
		return false
	}
	return strings.IndexFunc(v, func(r rune) bool { return r <= 32 || r > 126 }) < 0
}
