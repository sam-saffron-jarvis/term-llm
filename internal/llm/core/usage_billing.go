package core

// BillingMode says how a provider charges for a request.
type BillingMode string

const (
	// BillingUnknown means there is no evidence of who pays, or how. It must
	// never be shown as free.
	BillingUnknown BillingMode = ""
	// BillingMetered work is charged per use, at a price term-llm estimates.
	BillingMetered BillingMode = "metered"
	// BillingReported work is metered, and the provider said what it charged.
	BillingReported BillingMode = "reported"
	// BillingSubscription work is covered by a plan, with no charge per use.
	BillingSubscription BillingMode = "subscription"
)

// UsageBilling is the evidence of who billed a request.
type UsageBilling struct {
	Provider string      `json:",omitempty"` // providers.<name> config key
	Mode     BillingMode `json:",omitempty"`
	// PriceModel is the price catalog key of the model that ran, set when the
	// requested name is a local alias the catalog does not know.
	PriceModel string `json:",omitempty"`
	// ReportedCostUSD is set only with BillingReported.
	ReportedCostUSD float64 `json:",omitempty"`
}

// merged describes the sum of two requests. Whatever they disagree on becomes
// unknown, except that a missing receipt leaves metered work metered.
func (b UsageBilling) merged(other UsageBilling) UsageBilling {
	cost := b.ReportedCostUSD + other.ReportedCostUSD
	metered := func(m BillingMode) bool { return m == BillingMetered || m == BillingReported }
	if b.Mode != other.Mode {
		if metered(b.Mode) && metered(other.Mode) {
			b.Mode = BillingMetered
		} else {
			b.Mode = BillingUnknown
		}
	}
	if b.Provider != other.Provider {
		b.Provider = ""
	}
	if b.PriceModel != other.PriceModel {
		b.PriceModel = ""
	}
	b.ReportedCostUSD = 0
	if b.Mode == BillingReported {
		b.ReportedCostUSD = cost
	}
	return b
}

// addBilling must run before other's counters are added to u.
func (u *Usage) addBilling(other Usage) {
	switch {
	case other.BillableCountersZero() && other.Billing == UsageBilling{}:
	case u.BillableCountersZero() && u.Billing == UsageBilling{}:
		u.Billing = other.Billing
	default:
		u.Billing = u.Billing.merged(other.Billing)
	}
}

// StreamWithUsage lets a provider annotate usage events as they pass. Events
// are copied, so annotate never changes one the provider still holds.
func StreamWithUsage(stream Stream, annotate func(*Usage)) Stream {
	if selected, ok := stream.(selectedModelStream); ok {
		selected.Stream = StreamWithUsage(selected.Stream, annotate)
		return selected
	}
	return usageStream{stream, annotate}
}

type usageStream struct {
	Stream
	annotate func(*Usage)
}

func (s usageStream) Recv() (Event, error) {
	event, err := s.Stream.Recv()
	return AnnotateUsage(event, s.annotate), err
}

// AnnotateUsage applies annotate to a copy of an event's counters. Checkpoints
// count: a provider-run tool loop reports most of its usage through them.
func AnnotateUsage(event Event, annotate func(*Usage)) Event {
	if event.Use != nil {
		usage := *event.Use
		annotate(&usage)
		event.Use = &usage
	}
	return event
}
