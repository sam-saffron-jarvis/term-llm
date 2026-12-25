package sessioncost

import (
	"cmp"
	"context"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/ui"
	"github.com/term-llm/term-llm/internal/usage"
)

// maxAgents bounds the breakdown, never the totals.
const maxAgents = 200

// Spend is money charged per use. USD is null when none of it is known, and a
// lower bound when Partial. Subscription work adds nothing.
type Spend struct {
	USD          *float64 `json:"usd"`
	ReportedUSD  float64  `json:"reported_usd"`  // The provider's own figure.
	EstimatedUSD float64  `json:"estimated_usd"` // Tokens at list price.
	Partial      bool     `json:"partial"`
}

// APIValue is a dollar valuation of API usage. USD is nil if none of the
// work could be priced, or a lower bound when some prices are missing.
type APIValue struct {
	USD     *float64 `json:"usd"`
	Partial bool     `json:"partial"`
}

// Known is the priced part, zero when there is none.
func (v APIValue) Known() float64 {
	if v.USD == nil {
		return 0
	}
	return *v.USD
}

// Cost gives overlapping views of the same work. Never add them together.
type Cost struct {
	Spend     Spend    `json:"spend"`     // Metered work only.
	APIValue  APIValue `json:"api_value"` // All work at API list price.
	Effective APIValue `json:"effective"` // Receipts where available, list price otherwise.
}

// Agent is one session of the delegation tree.
type Agent struct {
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	Depth           int    `json:"depth"`
	Agent           string `json:"agent,omitempty"`
	Title           string `json:"title,omitempty"`
	Model           string `json:"model,omitempty"`
	Own             Cost   `json:"own"`
	Total           Cost   `json:"total"`
}

// Report includes the bounded, root-first agent list only on request.
type Report struct {
	SessionID       string  `json:"session_id"`
	Total           Cost    `json:"total"`
	Own             Cost    `json:"own"`
	Descendants     Cost    `json:"descendants"`
	Agents          []Agent `json:"agents,omitempty"`
	AgentsTruncated bool    `json:"agents_truncated,omitempty"`
}

// Load reports a session's recorded cost. ok is false when the session is not
// recorded, or the store keeps no usage.
func Load(ctx context.Context, store session.Store, sessionID string, details bool) (report Report, ok bool, err error) {
	tree, ok, err := session.UsageTree(ctx, store, sessionID, details)
	if err != nil || !ok || len(tree) == 0 {
		return Report{}, false, err
	}
	return rollupTree(sessionID, tree, details), true, nil
}

// Rollup totals a tree of sessions under rootID, including the agent breakdown.
func Rollup(rootID string, tree []session.UsageTreeSession) Report {
	return rollupTree(rootID, tree, true)
}

func rollupTree(rootID string, tree []session.UsageTreeSession, details bool) Report {
	r := rollup{
		prices: usage.NewPricingFetcher(), children: map[string][]*session.UsageTreeSession{},
		unpriced: map[string]bool{}, report: Report{SessionID: rootID}, details: details,
	}
	var root *session.UsageTreeSession
	for i := range tree {
		if node := &tree[i]; node.ID == rootID {
			root = node
		} else {
			r.children[node.ParentID] = append(r.children[node.ParentID], node)
		}
	}
	if root == nil {
		return r.report
	}
	own, delegated := r.add(root, 0)
	r.report.Own, r.report.Descendants = own.cost(), delegated.cost()
	r.report.Total = own.plus(delegated).cost()
	return r.report
}

type rollup struct {
	details  bool
	prices   *usage.PricingFetcher
	children map[string][]*session.UsageTreeSession
	unpriced map[string]bool // Looking up a missing price again is slow.
	report   Report
}

// add prices a session and, once each, the sessions below it.
//
// A terminal parent records its delegated work on itself as well as on the
// child sessions; a web parent leaves it to the children. The children say more
// about who charged, so they win unless they hold less of the work, as they do
// after one is deleted.
func (r *rollup) add(node *session.UsageTreeSession, depth int) (own, delegated tally) {
	index := len(r.report.Agents)
	if r.details && index < maxAgents {
		r.report.Agents = append(r.report.Agents, Agent{
			SessionID: node.ID, ParentSessionID: node.ParentID, Depth: depth,
			Agent: node.Agent, Title: node.Title, Model: node.Model,
		})
		defer func() {
			r.report.Agents[index].Own = own.cost()
			r.report.Agents[index].Total = own.plus(delegated).cost()
		}()
	} else if r.details {
		r.report.AgentsTruncated = true
	}
	own, recorded := r.priceSession(node)
	children := r.children[node.ID]
	delete(r.children, node.ID) // A corrupt parent cycle must not recurse.
	for _, child := range children {
		childOwn, below := r.add(child, depth+1)
		delegated = delegated.plus(childOwn).plus(below)
	}
	if recorded.tokens > delegated.tokens {
		delegated = recorded
	}
	return own, delegated
}

// priceSession prices a session's rows, keeping what it did itself apart from
// what it recorded for its delegates.
func (r *rollup) priceSession(node *session.UsageTreeSession) (own, delegated tally) {
	var recorded core.Usage
	for _, row := range node.Usage {
		usage := row.Tokens()
		recorded.Add(usage)
		if row.Kind == session.ModelUsageSubagent {
			r.price(&delegated, node, row)
		} else {
			r.price(&own, node, row)
		}
	}
	unrecorded := core.Usage{
		InputTokens: max(0, node.Total.InputTokens-recorded.InputTokens), OutputTokens: max(0, node.Total.OutputTokens-recorded.OutputTokens),
		CachedInputTokens: max(0, node.Total.CachedInputTokens-recorded.CachedInputTokens), CacheWriteTokens: max(0, node.Total.CacheWriteTokens-recorded.CacheWriteTokens),
	}
	switch {
	case unrecorded.BillableCountersZero():
	case len(node.Usage) == 0 && node.ParentID != "":
		// A delegate from before attribution ran one model throughout.
		r.price(&own, node, session.NewModelUsage(node.Model, session.ModelUsageMain, unrecorded, 0, 0))
	default:
		own.unattributed(unrecorded)
	}
	return own, delegated
}

// tally accumulates cost. A known flag separates a real zero from no answer.
type tally struct {
	tokens                     int
	reported, estimated, value float64
	withoutReceipt             float64 // List price for work without receipts, including plans.
	charged, valued            bool    // Some work was charged, or priced, at a known amount.
	chargePartial, partial     bool
	effectivePartial           bool
}

func billableTokens(u core.Usage) int {
	return u.InputTokens + u.OutputTokens + u.CachedInputTokens + u.CacheWriteTokens
}

func (t *tally) unattributed(u core.Usage) {
	t.tokens += billableTokens(u)
	t.partial, t.chargePartial, t.effectivePartial = true, true, true
}

func (r *rollup) price(t *tally, node *session.UsageTreeSession, row session.ModelUsage) {
	usage := row.Tokens()
	usage.Billing = RowBilling(node.Provider, node.Model, row)
	reported := usage.Billing.Mode == core.BillingReported
	if usage.BillableCountersZero() && usage.WebSearchRequests == 0 && usage.Billing.ReportedCostUSD == 0 {
		return // Timing only.
	}
	t.tokens += billableTokens(usage)
	list, priced := r.listPrice(row.Model, usage)
	// A receipt proves spend, not retail value: it can include credits or
	// discounts even when we have no price for this model.
	if priced {
		t.value, t.valued = t.value+list, true
	} else {
		t.partial = true
	}
	// A receipt replaces this row's estimate, even if the charge was zero.
	// Once rows are combined, that overlap cannot be inferred from the totals.
	if !reported && priced {
		t.withoutReceipt += list
	} else if !reported {
		t.effectivePartial = true
	}
	switch mode := usage.Billing.Mode; {
	case mode == core.BillingSubscription:
	case reported:
		t.reported, t.charged = t.reported+usage.Billing.ReportedCostUSD, true
	case mode == core.BillingMetered && priced:
		t.estimated, t.charged = t.estimated+list, true
	default:
		t.chargePartial = true
	}
}

func (r *rollup) listPrice(model string, usage core.Usage) (float64, bool) {
	key := strings.TrimSpace(cmp.Or(usage.Billing.PriceModel, model))
	if r.unpriced[key] {
		return 0, false
	}
	estimate := ui.PriceAggregateUsageWith(r.prices, key, usage)
	if estimate.Priced == 0 {
		r.unpriced[key] = true
	}
	return estimate.CostUSD, estimate.Priced > 0
}

func (t tally) plus(other tally) tally {
	return tally{
		tokens:           t.tokens + other.tokens,
		reported:         t.reported + other.reported,
		estimated:        t.estimated + other.estimated,
		value:            t.value + other.value,
		withoutReceipt:   t.withoutReceipt + other.withoutReceipt,
		charged:          t.charged || other.charged,
		valued:           t.valued || other.valued,
		chargePartial:    t.chargePartial || other.chargePartial,
		partial:          t.partial || other.partial,
		effectivePartial: t.effectivePartial || other.effectivePartial,
	}
}

func (t tally) cost() Cost {
	cost := Cost{
		Spend:     Spend{ReportedUSD: t.reported, EstimatedUSD: t.estimated, Partial: t.chargePartial},
		APIValue:  APIValue{Partial: t.partial},
		Effective: APIValue{Partial: t.effectivePartial},
	}
	if spend := t.reported + t.estimated; t.charged || !t.chargePartial {
		cost.Spend.USD = &spend
	}
	if t.valued || !t.partial {
		cost.APIValue.USD = &t.value
	}
	if t.valued || t.charged || !t.effectivePartial {
		usd := t.reported + t.withoutReceipt
		cost.Effective.USD = &usd
	}
	return cost
}
