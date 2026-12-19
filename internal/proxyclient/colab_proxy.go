package proxyclient

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/fileprivacy"
)

// ValidateColabProxyToken requires a scoped proxy client token (sk-tlp-...),
// rejecting Google OAuth credentials, admin keys, and whitespace/control chars.
func ValidateColabProxyToken(token string) error {
	if !strings.HasPrefix(token, "sk-tlp-") || token == "sk-tlp-" {
		return errors.New("Colab proxy requires a scoped proxy client token (sk-tlp-…)")
	}
	return validateNativeToken("Colab", token, "ya29.")
}

// ValidateColabProxyURL normalizes and validates a Colab proxy route URL.
// It requires HTTPS (or HTTP only on loopback), no userinfo/query/fragment,
// and a non-root route mount path such as /colab.
func ValidateColabProxyURL(raw string) (string, error) {
	root, err := canonicalRoot(strings.TrimSpace(raw))
	if err != nil {
		return "", errors.New("Colab proxy URL must be an HTTPS route URL (or loopback HTTP) without userinfo, query or fragment")
	}
	u, err := url.Parse(root)
	if err != nil {
		return "", errors.New("invalid Colab proxy URL")
	}
	if u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", errors.New("Colab proxy URL must use HTTPS unless targeting loopback")
		}
	}
	if u.EscapedPath() == "" || u.EscapedPath() == "/" {
		return "", errors.New("Colab proxy URL must include the route mount path (for example /colab)")
	}
	return root, nil
}

// ColabStateDir returns a private per-route state directory so proxied Colab
// sessions and logs stay isolated from ~/.config/colab-cli.
func ColabStateDir(root string) (string, error) {
	canonical, err := ValidateColabProxyURL(root)
	if err != nil {
		return "", err
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	dir := filepath.Join(configDir, "term-llm", "proxy-colab", hex.EncodeToString(sum[:8]))
	if err := fileprivacy.MkdirAll(dir); err != nil {
		return "", err
	}
	return dir, nil
}
