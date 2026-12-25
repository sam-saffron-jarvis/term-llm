package serve

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/term-llm/term-llm/internal/app/serve/browserauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func hubTestAssertionCredential(t *testing.T) (*ecdsa.PrivateKey, webauthn.Credential) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoErr(t, err)
	publicKey, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: key.X.FillBytes(make([]byte, 32)), -3: key.Y.FillBytes(make([]byte, 32))})
	must.NoErr(t, err)
	return key, webauthn.Credential{ID: []byte("cmd-local-credential"), PublicKey: publicKey, Flags: webauthn.CredentialFlags{UserPresent: true, UserVerified: true}}
}

func hubTestAssertionBody(t *testing.T, key *ecdsa.PrivateKey, credential webauthn.Credential, challenge, origin, rpID string) string {
	t.Helper()
	clientData, err := json.Marshal(map[string]any{"type": "webauthn.get", "challenge": challenge, "origin": origin})
	must.NoErr(t, err)
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 37)
	copy(authData, rpHash[:])
	authData[32] = byte(protocol.FlagUserPresent | protocol.FlagUserVerified)
	binary.BigEndian.PutUint32(authData[33:], 1)
	clientHash := sha256.Sum256(clientData)
	signed := append(append([]byte(nil), authData...), clientHash[:]...)
	digest := sha256.Sum256(signed)
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	must.NoErr(t, err)
	encode := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{"id": encode(credential.ID), "rawId": encode(credential.ID), "type": "public-key", "response": map[string]any{"clientDataJSON": encode(clientData), "authenticatorData": encode(authData), "signature": encode(signature), "userHandle": nil}, "clientExtensionResults": map[string]any{}})
	must.NoErr(t, err)
	return string(body)
}

func hubTestRegistrationBody(t *testing.T, credential webauthn.Credential, challenge, origin, rpID string) string {
	t.Helper()
	clientData, err := json.Marshal(map[string]any{"type": "webauthn.create", "challenge": challenge, "origin": origin})
	must.NoErr(t, err)
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 0, 37+16+2+len(credential.ID)+len(credential.PublicKey))
	authData = append(authData, rpHash[:]...)
	authData = append(authData, byte(protocol.FlagUserPresent|protocol.FlagUserVerified|protocol.FlagAttestedCredentialData), 0, 0, 0, 0)
	authData = append(authData, make([]byte, 16)...)
	length := make([]byte, 2)
	binary.BigEndian.PutUint16(length, uint16(len(credential.ID)))
	authData = append(authData, length...)
	authData = append(authData, credential.ID...)
	authData = append(authData, credential.PublicKey...)
	attestation, err := cbor.Marshal(map[string]any{"fmt": "none", "authData": authData, "attStmt": map[string]any{}})
	must.NoErr(t, err)
	encode := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{"id": encode(credential.ID), "rawId": encode(credential.ID), "type": "public-key", "response": map[string]any{"clientDataJSON": encode(clientData), "attestationObject": encode(attestation), "transports": []string{"internal"}}, "clientExtensionResults": map[string]any{}})
	must.NoErr(t, err)
	return string(body)
}

func beginHubTestBootstrapRegistration(t *testing.T, s *testPasskeyHub, grant *http.Cookie, name, remote string) (string, *http.Cookie) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/bootstrap/register/begin", strings.NewReader(`{"display_name":"`+name+`"}`))
	request.RemoteAddr = remote
	request.Header.Set("Origin", s.passkey.Endpoint.Origin)
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(grant)
	response := webtest.Serve(s.handler().ServeHTTP, request)
	webtest.Status(t, response, http.StatusOK, "registration begin")
	var options struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	must.NoErr(t, json.Unmarshal(response.Body.Bytes(), &options))
	var ceremony *http.Cookie
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == browserauth.LoginCeremonyCookieName {
			ceremony = cookie
		}
	}
	if ceremony == nil {
		return "", nil
	}
	return options.PublicKey.Challenge, ceremony
}
