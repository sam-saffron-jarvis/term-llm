package csp

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	apphub "github.com/term-llm/term-llm/internal/app/serve/hub"
	"github.com/term-llm/term-llm/internal/widgets"
)

// Host is a serve process's policy mode plus its violation recorder. A nil
// Host behaves as report-only and discards reports.
type Host struct {
	mode    Mode
	reports *Recorder
	peers   *apphub.ClientPeerResolver
}

// Configure resolves the mode (--csp over serve.csp) and returns a Host whose
// report rate limits key on the client address, honouring X-Forwarded-For
// only from trustedProxies (the --passkey-trusted-proxy list).
func Configure(flagValue, configValue string, trustedProxies []string) (*Host, error) {
	mode, err := ResolveMode(flagValue, configValue)
	if err != nil {
		return nil, err
	}
	peers, err := apphub.NewClientPeerResolver(trustedProxies)
	if err != nil {
		return nil, err
	}
	return &Host{mode: mode, reports: NewRecorder(), peers: peers}, nil
}

// ResolveMode applies the --csp flag over serve.csp; both empty is report-only.
func ResolveMode(flagValue, configValue string) (Mode, error) {
	if strings.TrimSpace(flagValue) != "" {
		mode, err := ParseMode(flagValue)
		if err != nil {
			return "", fmt.Errorf("invalid --csp: %w", err)
		}
		return mode, nil
	}
	mode, err := ParseMode(configValue)
	if err != nil {
		return "", fmt.Errorf("invalid serve.csp: %w", err)
	}
	return mode, nil
}

// Mode returns the configured mode, defaulting to report-only.
func (h *Host) Mode() Mode {
	if h == nil || h.mode == "" {
		return ModeReportOnly
	}
	return h.mode
}

// ApplyShell sets the policy for one rendered shell document under basePath.
// Inline bootstrap scripts are allowed by hash, so page must be the final
// bytes sent. extra holds origins declared by enabled extensions.
func (h *Host) ApplyShell(header http.Header, page []byte, basePath string, extra Sources) {
	mode := h.Mode()
	policy := Policy{ReportURI: basePath + ReportPath}
	if mode != ModeOff {
		policy.ScriptHashes = InlineScriptHashes(page)
		policy.Extra = extra
	}
	Apply(header, mode, policy)
}

// Site describes where a serve process's UI is visible to browsers.
type Site struct {
	// BasePath is the UI mount on the request's own host.
	BasePath string
	// PublicURL is the browser-visible origin and optional prefix behind a
	// named reverse proxy, which may forward with a loopback Host.
	PublicURL string
	// ViaHub reports whether r carries the node token, which only the Hub
	// injects and which makes it strip client-supplied forwarding headers.
	ViaHub func(*http.Request) bool
	// NoToken marks a node without a token, which the Hub reaches without
	// one: its forwarding headers are always used. Such a node's reports are
	// no more trusted than any other request to it.
	NoToken bool
}

// scope lists the documents r may report on: the request's host below
// BasePath, the public URL's host below BasePath or its own prefix, and,
// for Hub requests, the Hub's public host (X-Forwarded-Host) below the node
// mount only.
func (s Site) scope(r *http.Request) Scope {
	scope := Scope{{Host: r.Host, Prefix: s.BasePath}}
	if u, err := url.Parse(strings.TrimSpace(s.PublicURL)); err == nil && u.Host != "" {
		scope = append(scope, ScopeRule{Host: u.Host, Prefix: s.BasePath})
		if p := strings.TrimRight(u.Path, "/"); p != "" {
			scope = append(scope, ScopeRule{Host: u.Host, Prefix: p})
		}
	}
	if s.NoToken || (s.ViaHub != nil && s.ViaHub(r)) {
		if mount := r.Header.Get(widgets.PublicPrefixHeader); mount != "" {
			scope = append(scope, ScopeRule{Host: r.Header.Get("X-Forwarded-Host"), Prefix: mount})
		}
	}
	return scope
}

// Report serves the report endpoint for site. Reports must describe a
// document in site's scope (see Site.scope).
func (h *Host) Report(w http.ResponseWriter, r *http.Request, site Site) {
	var reports *Recorder
	var peers *apphub.ClientPeerResolver
	if h != nil {
		reports, peers = h.reports, h.peers
	}
	reports.serve(w, r, peers.Peer(r), site.scope(r))
}

// ReportHandler serves Report for site.
func (h *Host) ReportHandler(site Site) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h.Report(w, r, site) }
}

// Status is the CSP section of the extensions status response.
type Status struct {
	Mode       Mode        `json:"mode"`
	Violations []Violation `json:"violations"`
}

// Status reports the mode and recent violations, newest first.
func (h *Host) Status() *Status {
	var reports *Recorder
	if h != nil {
		reports = h.reports
	}
	return &Status{Mode: h.Mode(), Violations: reports.Recent()}
}
