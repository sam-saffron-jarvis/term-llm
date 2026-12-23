package sharing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	internalreasoning "github.com/term-llm/term-llm/internal/reasoning"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/export"
	"github.com/term-llm/term-llm/internal/share"
)

// Endpoints owns publisher caching and serialized provider invocations.
// Its zero value is ready for use; it must not be copied after first use.
type Endpoints struct {
	// PublisherFactory optionally overrides publisher construction before serving.
	PublisherFactory        func() (share.Publisher, error)
	shareMu                 sync.Mutex
	shareCacheKey           string
	shareCachedPublisher    share.Publisher
	shareCachedCapabilities share.Capabilities
	shareCachedErr          error
	shareCacheUntil         time.Time
	shareBuildFlight        chan struct{}
	shareInvocation         chan struct{}
}

// Host supplies the current sharing configuration and durable transcript store.
type Host interface {
	SharingConfig() *config.Config
	SharingStore() session.Store
}

type sessionShareRequest struct {
	AnchorMessageID int64              `json:"anchor_message_id"`
	Scope           session.ShareScope `json:"scope"`
	Visibility      share.Visibility   `json:"visibility,omitempty"`
	Public          *bool              `json:"public,omitempty"`
	// IncludeImages defaults to true. False omits every image from the share.
	IncludeImages *bool `json:"include_images,omitempty"`
	// IncludeAudio requires explicit consent on every share request.
	IncludeAudio bool `json:"include_audio,omitempty"`
	// IncludeTools defaults to true. False removes tool calls and output from
	// conversation shares; response shares never include tool activity.
	IncludeTools *bool `json:"include_tools,omitempty"`
}

type sessionShareResponse struct {
	Provider   share.ProviderID   `json:"provider"`
	ID         string             `json:"id"`
	URL        string             `json:"url"`
	SourceURL  string             `json:"source_url,omitempty"`
	Visibility share.Visibility   `json:"visibility"`
	Ready      bool               `json:"ready"`
	Scope      session.ShareScope `json:"scope"`

	GistID     string `json:"gist_id,omitempty"`
	GistURL    string `json:"gist_url,omitempty"`
	PreviewURL string `json:"preview_url,omitempty"`
	Public     *bool  `json:"public,omitempty"`
}

type CapabilitiesResponse struct {
	Enabled           bool               `json:"enabled"`
	Provider          share.Provider     `json:"provider"`
	Operations        []share.Operation  `json:"operations"`
	Visibilities      []share.Visibility `json:"visibilities"`
	DefaultVisibility share.Visibility   `json:"default_visibility"`
	Help              string             `json:"help,omitempty"`
	Notes             []string           `json:"notes,omitempty"`
	Limits            map[string]any     `json:"limits,omitempty"`
	AssetMediaTypes   []string           `json:"asset_media_types,omitempty"`
}

const (
	sharingCacheTTL      = time.Minute
	sharingErrorCacheTTL = 5 * time.Second
)

func shareConfigCacheKey(cfg config.ShareConfig) string {
	encoded, _ := json.Marshal(cfg)
	return string(encoded)
}

func (s *Endpoints) buildSharingPublisher(host Host) (share.Publisher, error) {
	if s.PublisherFactory != nil {
		return s.PublisherFactory()
	}
	return share.NewPublisher(sharingConfigSnapshot(host))
}

// Provider caches both the publisher and validated capabilities. The
// config-derived key invalidates the cache if an embedding reloads cfgRef in
// place, while the TTL bounds stale provider state. A shared flight prevents
// concurrent modal/API requests from spawning duplicate capability helpers.
func (s *Endpoints) Provider(host Host, ctx context.Context) (share.Publisher, share.Capabilities, error) {
	key := shareConfigCacheKey(sharingConfigSnapshot(host))
	for {
		now := time.Now()
		s.shareMu.Lock()
		if s.shareCacheKey == key && now.Before(s.shareCacheUntil) {
			publisher, capabilities, err := s.shareCachedPublisher, s.shareCachedCapabilities, s.shareCachedErr
			s.shareMu.Unlock()
			return publisher, capabilities, err
		}
		if flight := s.shareBuildFlight; flight != nil {
			s.shareMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, share.Capabilities{}, share.NewError(share.ErrorProvider, "sharing was canceled")
			case <-flight:
				continue
			}
		}
		flight := make(chan struct{})
		s.shareBuildFlight = flight
		s.shareMu.Unlock()

		publisher, err := s.buildSharingPublisher(host)
		var capabilities share.Capabilities
		if err == nil {
			err = s.withInvocation(ctx, func() error {
				var capabilityErr error
				capabilities, capabilityErr = publisher.Capabilities(ctx)
				return capabilityErr
			})
		}
		if err == nil {
			if capabilityErr := share.ValidateCapabilities(capabilities); capabilityErr != nil {
				err = share.NewError(share.ErrorProtocol, "sharing provider returned invalid capabilities")
			}
		}
		ttl := sharingCacheTTL
		if err != nil {
			ttl = sharingErrorCacheTTL
		}
		s.shareMu.Lock()
		s.shareCacheKey = key
		s.shareCachedPublisher = publisher
		s.shareCachedCapabilities = capabilities
		s.shareCachedErr = err
		s.shareCacheUntil = time.Now().Add(ttl)
		close(flight)
		s.shareBuildFlight = nil
		s.shareMu.Unlock()
		return publisher, capabilities, err
	}
}

func (s *Endpoints) withInvocation(ctx context.Context, fn func() error) error {
	s.shareMu.Lock()
	if s.shareInvocation == nil {
		s.shareInvocation = make(chan struct{}, 1)
	}
	slot := s.shareInvocation
	s.shareMu.Unlock()
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
		return fn()
	case <-ctx.Done():
		return share.NewError(share.ErrorProvider, "sharing was canceled")
	}
}

func (s *Endpoints) HandleCapabilities(host Host, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if host.SharingStore() == nil {
		wire.WriteJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	_, capabilities, err := s.Provider(host, r.Context())
	if err != nil {
		writeShareError(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, CapabilitiesResponse{
		Enabled: true, Provider: capabilities.Provider, Operations: capabilities.Operations,
		Visibilities: capabilities.Visibilities, DefaultVisibility: capabilities.DefaultVisibility,
		Help: capabilities.Provider.Help, Notes: capabilities.Notes, Limits: capabilities.Limits,
		AssetMediaTypes: capabilities.AssetMediaTypes,
	})
}

func (s *Endpoints) HandleCreate(host Host, w http.ResponseWriter, r *http.Request, sessionID string) {
	if host.SharingStore() == nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session history is unavailable")
		return
	}
	var req sessionShareRequest
	if err := wire.DecodeJSONBody(r, &req); err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if req.Scope != session.ShareScopeResponse && req.Scope != session.ShareScopeConversation {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "scope must be response or conversation")
		return
	}

	sess, err := host.SharingStore().Get(r.Context(), sessionID)
	if err != nil || sess == nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session not found")
		return
	}
	messages, _, err := session.LoadScrollbackWithBoundary(r.Context(), host.SharingStore(), sess)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to load session transcript")
		return
	}
	selection, err := export.SelectShare(messages, req.AnchorMessageID, req.Scope)
	if errors.Is(err, export.ErrInvalidShareAnchor) {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "anchor must identify a visible assistant response in this session")
		return
	}
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	publisher, capabilities, err := s.Provider(host, r.Context())
	if err != nil {
		writeShareError(w, err)
		return
	}
	visibility := req.Visibility
	if visibility == "" {
		if req.Public != nil {
			if *req.Public {
				visibility = share.VisibilityPublic
			} else {
				visibility = share.VisibilityUnlisted
			}
		} else {
			visibility = capabilities.DefaultVisibility
		}
	}
	if !capabilities.SupportsVisibility(visibility) {
		writeShareError(w, share.NewError(share.ErrorUnsupportedVisibility, fmt.Sprintf("%s visibility is not supported by %s", visibility, capabilities.Provider.Name)))
		return
	}

	reasoningConfig := config.DefaultReasoningConfig()
	if host.SharingConfig() != nil {
		reasoningConfig = host.SharingConfig().ResolveReasoning("chat")
	}
	opts := export.Options{
		IncludeReasoningSummaries: internalreasoning.ExportSummaries(reasoningConfig),
		Partial:                   req.Scope == session.ShareScopeConversation,
		ResponseOnly:              req.Scope == session.ShareScopeResponse,
		IncludeAudio:              req.IncludeAudio,
		// Point-in-time web shares deliberately never include raw reasoning and
		// are never persisted, so a later whole-session update cannot widen them.
		IncludeRawReasoning: false,
		Media:               selection.Media,
	}
	if req.Scope == session.ShareScopeConversation && req.IncludeTools != nil && !*req.IncludeTools {
		var media []core.MediaArtifact
		selection.Messages, media = export.StripToolActivity(selection.Messages)
		opts.Media = append(opts.Media, media...)
	}
	opts.Images, opts.AssetMediaTypes = export.ShareImageOptions(capabilities, req.IncludeImages == nil || *req.IncludeImages)
	files, err := export.ShareBundle(sess, selection.Messages, opts)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to render share")
		return
	}
	name := strings.TrimSpace(sess.PreferredShortTitle())
	if name == "" {
		name = session.ShortID(sess.ID)
	}
	description := fmt.Sprintf("term-llm conversation through %s", name)
	if req.Scope == session.ShareScopeResponse {
		description = fmt.Sprintf("term-llm assistant response from %s", name)
	}
	var created share.Result
	err = s.withInvocation(r.Context(), func() error {
		var createErr error
		created, createErr = publisher.Create(r.Context(), share.Request{
			RequestID: share.NewRequestID(), Title: name, Description: description,
			Visibility: visibility, Entrypoint: "index.html", Files: files,
		})
		return createErr
	})
	if err != nil {
		writeShareError(w, err)
		return
	}
	if created.Provider == "" {
		created.Provider = capabilities.Provider.ID
	}
	if created.Provider != capabilities.Provider.ID {
		writeShareError(w, share.NewError(share.ErrorProtocol, "sharing provider returned a mismatched provider identity"))
		return
	}
	response := sessionShareResponse{
		Provider: created.Provider, ID: created.ID, URL: created.URL, SourceURL: created.SourceURL,
		Visibility: created.Visibility, Ready: created.Ready, Scope: req.Scope,
	}
	if created.Provider == share.ProviderGitHub {
		public := created.Visibility == share.VisibilityPublic
		response.GistID, response.GistURL, response.PreviewURL, response.Public = created.ID, created.SourceURL, created.URL, &public
	}
	wire.WriteJSON(w, http.StatusCreated, response)
}

func writeShareError(w http.ResponseWriter, err error) {
	typed := share.AsError(err)
	status := http.StatusBadGateway
	switch typed.Code {
	case share.ErrorDependencyMissing, share.ErrorAuthRequired:
		status = http.StatusServiceUnavailable
	case share.ErrorTimeout:
		status = http.StatusGatewayTimeout
	case share.ErrorUnsupportedVisibility:
		status = http.StatusBadRequest
	}
	writeError(w, status, string(typed.Code), typed.Error())
}

func sharingConfigSnapshot(host Host) config.ShareConfig {
	if host.SharingConfig() == nil {
		return config.ShareConfig{}
	}
	return host.SharingConfig().Share
}

// writeError preserves the project-style error shape used by sharing providers.
func writeError(w http.ResponseWriter, status int, code, message string) {
	wire.WriteJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
