// Package exchange derives short-lived relay credentials using OAuth 2.0 JWT
// bearer or refresh-token grants.
package exchange

import (
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
)

type Config struct {
	Type                     string  `json:"type" yaml:"type"`
	Secret                   string  `json:"secret" yaml:"secret"`
	TokenURL                 string  `json:"token_url" yaml:"token_url"`
	AllowedOrigin            string  `json:"allowed_origin" yaml:"allowed_origin"`
	Signing                  Signing `json:"signing,omitzero" yaml:"signing,omitempty"`
	AssertionLifetimeSeconds int     `json:"assertion_lifetime_seconds,omitempty" yaml:"assertion_lifetime_seconds,omitempty"`
	Scope                    string  `json:"scope,omitempty" yaml:"scope,omitempty"`
	Claims                   Claims  `json:"claims,omitzero" yaml:"claims,omitempty"`
}
type Signing struct {
	Algorithm string `json:"algorithm" yaml:"algorithm"`
	KeyField  string `json:"key_field,omitempty" yaml:"key_field,omitempty"`
	Kid       *Field `json:"kid,omitempty" yaml:"kid,omitempty"`
}
type Field struct {
	Field string `json:"field" yaml:"field"`
}
type Claims struct {
	Issuer      string `json:"iss,omitempty" yaml:"iss,omitempty"`
	IssuerField string `json:"iss_field,omitempty" yaml:"iss_field,omitempty"`
	Audience    string `json:"aud" yaml:"aud"`
	Subject     string `json:"sub,omitempty" yaml:"sub,omitempty"`
	Scope       string `json:"scope,omitempty" yaml:"scope,omitempty"`
}

type signingSecret struct {
	keys     map[string]*rsa.PrivateKey
	metadata map[string]string
	refresh  *refreshCredential
}

func privateKey(value string) *rsa.PrivateKey {
	block, rest := pem.Decode([]byte(value))
	if block == nil || len(block.Headers) != 0 || strings.TrimSpace(string(rest)) != "" || !strings.HasPrefix(strings.TrimSpace(value), "-----BEGIN "+block.Type+"-----") {
		return nil
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil
		}
		key, _ = parsed.(*rsa.PrivateKey)
	case "RSA PRIVATE KEY":
		key, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
	}
	if key == nil || key.N.BitLen() < 2048 || key.N.BitLen() > 8192 || key.Validate() != nil {
		return nil
	}
	return key
}

func parseSecret(format, value string) (signingSecret, error) {
	s := signingSecret{keys: map[string]*rsa.PrivateKey{}, metadata: map[string]string{}}
	if len(value) > 16<<10 || strings.ContainsRune(value, 0) {
		return s, errors.New("signing secret exceeds 16 KiB or contains a NUL")
	}
	switch format {
	case "pem":
		if k := privateKey(value); k != nil {
			s.keys[""] = k
		}
	case "json":
		var fields map[string]json.RawMessage
		if json.Unmarshal([]byte(value), &fields) != nil || fields == nil {
			return s, errors.New("expected a JSON object with a signing key or OAuth refresh credential")
		}
		refresh, hasRefresh, err := parseRefreshFields(fields)
		if err != nil {
			return s, err
		}
		for name, raw := range fields {
			var v string
			if !safeText(name, 128) || json.Unmarshal(raw, &v) != nil {
				continue
			}
			if strings.Contains(v, "-----BEGIN") {
				if k := privateKey(v); k != nil {
					s.keys[name] = k
				}
				continue
			}
			// Only these public metadata fields may be projected into a claim or a JOSE header.
			switch name {
			case "client_email", "client_id", "issuer", "project_id", "private_key_id", "kid":
				if safeText(v, 512) {
					s.metadata[name] = v
				}
			}
		}
		if hasRefresh && len(s.keys) > 0 {
			return s, errors.New("JSON secret cannot combine RSA signing keys and an OAuth refresh token")
		}
		s.refresh = refresh
	default:
		return s, errors.New("a JSON or PEM structured secret is required")
	}
	if len(s.keys) == 0 && s.refresh == nil {
		return s, errors.New("expected an unencrypted RSA signing key (2048–8192 bits) or an OAuth authorized-user JSON with client_id and refresh_token")
	}
	return s, nil
}
func safeText(v string, limit int) bool {
	return v != "" && len(v) <= limit && strings.TrimSpace(v) == v && strings.IndexFunc(v, unicode.IsControl) < 0
}
func ValidateSecret(format, value string) error { _, err := parseSecret(format, value); return err }
func Fields(format, value string) (keyFields, publicFields []string) {
	if format != "json" {
		return nil, nil
	}
	s, err := parseSecret(format, value)
	if err != nil {
		return nil, nil
	}
	return slices.Sorted(maps.Keys(s.keys)), slices.Sorted(maps.Keys(s.metadata))
}

func validateURL(raw string, originOnly bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || strings.ContainsAny(raw, "?#\\") || !safeText(raw, 2048) {
		return false
	}
	if _, err := forwardhttp.Origin(raw); err != nil {
		return false
	}
	return !originOnly || u.EscapedPath() == "" || u.EscapedPath() == "/"
}
func validateConfig(c Config) error {
	if !validateURL(c.TokenURL, false) || !validateURL(c.AllowedOrigin, true) {
		return errors.New("expected an HTTPS token endpoint and HTTPS upstream origin without user info, query or fragment")
	}
	switch c.Type {
	case TypeJWTBearer:
		return validateJWTBearerConfig(c)
	case TypeRefreshToken:
		return validateRefreshConfig(c)
	default:
		return errors.New("expected an oauth2_jwt_bearer or oauth2_refresh_token exchange")
	}
}

func validateJWTBearerConfig(c Config) error {
	switch {
	case c.Signing.Algorithm != "RS256":
		return errors.New("expected an OAuth JWT bearer exchange with RS256 signing")
	case c.AssertionLifetimeSeconds < 1 || c.AssertionLifetimeSeconds > 3600:
		return errors.New("assertion lifetime must be 1–3600 seconds")
	case c.Scope != "" && c.Claims.Scope != "":
		return errors.New("supply scope either in the token request or in the signed claims")
	case (c.Claims.Issuer == "") == (c.Claims.IssuerField == ""):
		return errors.New("set exactly one of iss and iss_field")
	case !safeText(c.Claims.Audience, 2048):
		return errors.New("an audience is required")
	}
	for _, v := range []string{c.Claims.Subject, c.Claims.Issuer, c.Claims.Scope, c.Scope} {
		if v != "" && (!safeText(v, 4096) || strings.Contains(v, "-----BEGIN")) {
			return errors.New("invalid JWT claim or scope")
		}
	}
	return nil
}

func validateRefreshConfig(c Config) error {
	if c.TokenURL != googleTokenURL {
		return errors.New("OAuth refresh token exchange token_url must be https://oauth2.googleapis.com/token")
	}
	if c.AllowedOrigin != colabAllowedOrigin {
		return errors.New("OAuth refresh token exchange allowed_origin must be https://colab.research.google.com")
	}
	if c.Signing != (Signing{}) || c.AssertionLifetimeSeconds != 0 || c.Claims != (Claims{}) {
		return errors.New("OAuth refresh token exchange does not accept signing, assertion_lifetime_seconds, or claims")
	}
	if c.Scope != "" && (!safeText(c.Scope, 4096) || strings.Contains(c.Scope, "-----BEGIN")) {
		return errors.New("invalid OAuth scope")
	}
	return nil
}

// Waiting allows an explicitly declared stored key to be provisioned after
// operator-file startup. No grant made in this state can authorize a live key.
func Waiting(c Config, format string) (*Source, error) {
	if c.Type == TypeJWTBearer && c.AssertionLifetimeSeconds == 0 {
		c.AssertionLifetimeSeconds = 300
	}
	if err := validateConfig(c); err != nil {
		return nil, err
	}
	if c.Type == TypeRefreshToken {
		if format != "json" {
			return nil, errors.New("OAuth refresh token exchange requires a JSON secret")
		}
		return &Source{config: c, fingerprint: "unavailable:" + authority(c, ""), lastErr: errors.New("OAuth refresh secret missing; store the declared credential in Credentials")}, nil
	}
	if format == "pem" && (c.Signing.KeyField != "" || c.Signing.Kid != nil || c.Claims.IssuerField != "") || format == "json" && c.Signing.KeyField == "" {
		return nil, errors.New("signing fields do not match declared secret format")
	}
	return &Source{config: c, fingerprint: "unavailable:" + authority(c, ""), lastErr: errors.New("signing secret missing; store the declared key in Credentials")}, nil
}

// Compile parses a signing or refresh credential and resolves public claims without contacting the issuer.
func Compile(c Config, format, value string) (*Source, error) {
	if c.Type == TypeJWTBearer && c.AssertionLifetimeSeconds == 0 {
		c.AssertionLifetimeSeconds = 300
	}
	if err := validateConfig(c); err != nil {
		return nil, err
	}
	if c.Type == TypeRefreshToken {
		return compileRefresh(c, format, value)
	}
	s, err := parseSecret(format, value)
	if err != nil {
		return nil, err
	}
	key := s.keys[c.Signing.KeyField]
	if key == nil {
		return nil, errors.New("signing key field not found")
	}
	issuer := c.Claims.Issuer
	if issuer == "" {
		issuer = s.metadata[c.Claims.IssuerField]
		if issuer == "" {
			return nil, errors.New("issuer must reference a public field")
		}
	}
	var kid string
	if c.Signing.Kid != nil {
		kid = s.metadata[c.Signing.Kid.Field]
		if kid == "" {
			return nil, errors.New("key ID must reference a public field")
		}
	}
	return &Source{config: c, issuer: issuer, kid: kid, key: key, fingerprint: authority(c, issuer), client: newClient()}, nil
}

func compileRefresh(c Config, format, value string) (*Source, error) {
	if format != "json" {
		return nil, errors.New("OAuth refresh token exchange requires a JSON secret")
	}
	s, err := parseSecret(format, value)
	if err != nil {
		return nil, err
	}
	if s.refresh == nil {
		return nil, errors.New("OAuth refresh secret requires client_id and refresh_token")
	}
	issuer := s.refresh.clientID
	digest := s.refresh.digest()
	// client_id is shared across Google Colab CLI users, so bind the grant
	// fingerprint to the credential digest too: switching users requires reapproval.
	return &Source{
		config:      c,
		issuer:      issuer,
		refreshCred: s.refresh,
		credDigest:  digest,
		fingerprint: authority(c, issuer+":"+digest),
		client:      newClient(),
	}, nil
}

// Keep this encoding independent of config additions. The assertion's TTL is
// not the lifetime or authority of the access token granted to the relay.
func authority(c Config, issuer string) string {
	kid := ""
	if c.Signing.Kid != nil {
		kid = c.Signing.Kid.Field
	}
	data, _ := json.Marshal([]string{"v1", c.Type, c.Secret, c.TokenURL, c.AllowedOrigin,
		c.Signing.Algorithm, c.Signing.KeyField, kid, c.Scope, c.Claims.Scope,
		c.Claims.IssuerField, issuer, c.Claims.Audience, c.Claims.Subject})
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// HealthFingerprint invalidates old diagnostic evidence on key or credential
// rotation, even when the approved principal and its grant fingerprint remain the same.
func (s *Source) HealthFingerprint() string {
	if s.refreshCred != nil {
		return s.Fingerprint() + ":" + s.credDigest
	}
	if s.key == nil {
		return s.Fingerprint()
	}
	der := x509.MarshalPKCS1PublicKey(&s.key.PublicKey)
	h := sha256.Sum256(append(der, s.kid...))
	return s.Fingerprint() + ":" + hex.EncodeToString(h[:])
}
