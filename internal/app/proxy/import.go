package proxy

import (
	"maps"
	"net/http"

	"github.com/term-llm/term-llm/internal/app/proxy/routeconfig"
)

func (s *Service) importYAML(w http.ResponseWriter, r *http.Request) {
	var in routeconfig.Import
	// Bound the JSON envelope separately: escaped YAML may expand sixfold.
	if !readJSONLimit(w, r, &in, 6*maxConfig+1024) {
		return
	}
	incoming, err := decodeCurrentConfig([]byte(in.YAML), in.Mode != "replace")
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if len(incoming.Accounts) > 0 {
		fail(w, 400, "Account bootstrap references are operator-file-only")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checkConfigEdit(w, in.Revision) {
		return
	}
	if in.Mode == "replace" && s.mcp.Present() {
		fail(w, 409, "Replace would discard local MCP providers; merge instead")
		return
	}
	active := s.snap.config
	active.Money, err = s.currentMoneySettingsLocked(r.Context())
	if err != nil {
		fail(w, 503, "Money settings unavailable; configuration unchanged")
		return
	}
	c, err := in.Candidate(active, incoming)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	// Do not retarget an existing SRV reference as a side effect of importing.
	next := s.prepareConfigLocked(w, c, s.snap.upstreams)
	if next == nil {
		return
	}
	// Include retired references so the preview can show both origins.
	resolved := map[string]string{}
	maps.Copy(resolved, s.snap.upstreams)
	maps.Copy(resolved, next.upstreams)
	changes, err := in.Review(s.importKey, active, next.config, importGrantLoss(s.snap, next), resolved)
	switch {
	case err != nil:
		fail(w, 400, err.Error())
	case in.Preview:
		jsonReply(w, 200, changes)
	case changes.Empty():
		jsonReply(w, 200, map[string]int64{"revision": s.snap.revision})
	default:
		s.saveConfigLocked(w, next)
	}
}

// Like rebindGrants, preserve approvals unless the route goes away or changes
// between a relay and another kind of route. Show every affected route, even if
// a client is approved after the preview.
func importGrantLoss(current, next *snapshot) []string {
	lost := []string{}
	for _, old := range current.routes {
		r := next.routeByName(old.Name)
		if r == nil || r.Relay != old.Relay {
			lost = append(lost, old.Name)
		}
	}
	return lost
}
