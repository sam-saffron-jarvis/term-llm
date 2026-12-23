package proxy

import (
	"log"

	"github.com/term-llm/term-llm/internal/app/proxy/nativeusage/poll"
)

func (s *Service) openNativeUsage() {
	cache, err := poll.Open(s.opts.StateDir)
	if err != nil {
		log.Print("proxy: native usage interval unavailable; using the default")
	}
	s.nativeUsage = cache
	s.reconcileNativeUsageLocked()
}

// Publish all snapshot-dependent state together under s.mu. A policy change
// requiring a history read drops the lock only after publication. Callers
// must complete any live cancellation before publishing and reply using next.
func (s *Service) publishSnapshotLocked(next *snapshot) {
	previous := s.snap
	s.snap = next
	s.reconcileHealthLocked()
	s.reconcileNativeUsageLocked()
	if finish := s.prepareSpendingLocked(previous); finish != nil {
		s.mu.Unlock()
		defer s.mu.Lock()
		finish()
	}
}

func (s *Service) reconcileNativeUsageLocked() {
	if s.nativeUsage == nil || s.closing {
		return
	}
	s.nativeUsage.Reconcile(s.nativeUsageSourcesLocked())
}
