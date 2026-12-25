package hubhost

import (
	"context"
	"net/http"

	"github.com/term-llm/term-llm/internal/app/serve/browserauth"
	apphub "github.com/term-llm/term-llm/internal/app/serve/hub"
	"github.com/term-llm/term-llm/internal/hub"
)

// Run starts the Hub host from captured CLI values.
func Run(ctx context.Context, opts apphub.Options, invocation apphub.Invocation) error {
	return runServeHubWith(ctx, invocation, &opts)
}

// HandlerOptions configures an embedded Hub handler without starting collectors or a listener.
type HandlerOptions struct {
	RequireAuth       bool
	AuthMode          string
	Token             string
	RegistrationToken string
	BasePath          string
	Passkey           *browserauth.Runtime
	AttentionStore    *hub.AttentionProjectionStore
}

// Server is the Hub host's independently owned HTTP and reverse-connection state.
type Server = hubServer

// NewServer creates an embedded Hub without starting collectors or a listener.
func NewServer(registry *hub.Registry, store *hub.Store, opts HandlerOptions) *Server {
	s := newHubServer(registry, store)
	s.requireAuth, s.authMode, s.token = opts.RequireAuth, opts.AuthMode, opts.Token
	s.registrationToken, s.basePath, s.passkey = opts.RegistrationToken, opts.BasePath, opts.Passkey
	s.attentionStore = opts.AttentionStore
	return s
}

// Handler returns the configured Hub HTTP surface.
func (s *hubServer) Handler() http.Handler { return s.handler() }

// ReverseConnected reports whether the node has an active reverse connection.
func (s *hubServer) ReverseConnected(nodeID string) bool { return s.reverse.isConnected(nodeID) }

// CollectNodeAttention synchronizes a node's attention projection on demand.
func (s *hubServer) CollectNodeAttention(ctx context.Context, node hub.Node) error {
	return s.collectNodeAttention(ctx, node)
}

// ReverseMaxRequestBodyBytes bounds bodies accepted by the reverse-node transport.
const ReverseMaxRequestBodyBytes = hubReverseMaxRequestBodyBytes
