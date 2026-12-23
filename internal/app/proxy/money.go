package proxy

import (
	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

// Short names for the pricing evidence that proxy records carry.
type (
	MoneyRecord   = moneytimeline.MoneyRecord
	ObservedUsage = usagetap.ObservedUsage
	Money         = pricing.Money
	MoneyRate     = pricing.MoneyRate
)
