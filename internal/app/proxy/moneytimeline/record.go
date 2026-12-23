package moneytimeline

import (
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

// MoneyRecord is a frozen finish-time snapshot mapped by the owner from request
// JSON. App is explicit attribution, never inferred from prompt or User-Agent.
type MoneyRecord struct {
	Started                         time.Time
	DeviceID, Device, App, Provider string
	Tag                             string `json:"tag,omitempty"`
	Paused                          bool
	// Admission evidence is separate from the historical route label. A
	// successful call without usage must not look like a pending request.
	Revision   int64  `json:"revision,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
	Unmetered  bool   `json:"unmetered,omitempty"`
	Money      pricing.Money
	Usage      *usagetap.ObservedUsage `json:"usage,omitempty"`
}
