package sessioncost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

// Opus input is bundled at $5 per million tokens, so a row's cost is countable.
const pricedModel = "claude-opus-5"

func row(model string, millions int, mode core.BillingMode) session.ModelUsage {
	return session.ModelUsage{Model: model, Kind: session.ModelUsageMain, InputTokens: millions * 1_000_000, Billing: core.UsageBilling{Provider: "p", Mode: mode}}
}

func reported(millions int, usd float64) session.ModelUsage {
	r := row(pricedModel, millions, core.BillingReported)
	r.Billing.ReportedCostUSD = usd
	return r
}

func delegated(r session.ModelUsage) session.ModelUsage {
	r.Kind = session.ModelUsageSubagent
	return r
}

func node(id, parent string, rows ...session.ModelUsage) session.UsageTreeSession {
	return session.UsageTreeSession{ID: id, ParentID: parent, Model: pricedModel, Usage: rows}
}

// dollars prints a cost as "spend/value", with "?" for unknown and "+" for a
// lower bound.
func dollars(c Cost) string {
	one := func(usd *float64, partial bool) string {
		out := "?"
		if usd != nil {
			out = fmt.Sprintf("%.4g", *usd)
		}
		if partial {
			out += "+"
		}
		return out
	}
	return one(c.Spend.USD, c.Spend.Partial) + "/" + one(c.APIValue.USD, c.APIValue.Partial)
}

func TestRollup(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	metered := row(pricedModel, 1, core.BillingMetered)
	plan := row(pricedModel, 1, core.BillingSubscription)
	unknown := row(pricedModel, 1, core.BillingUnknown)
	old := session.ModelUsage{Model: pricedModel, Kind: session.ModelUsageMain, InputTokens: 1_000_000}
	onBedrock := func(n session.UsageTreeSession) session.UsageTreeSession {
		n.Provider = "Bedrock (global.anthropic.claude-opus-5, us-west-2)"
		return n
	}
	withTotal := func(n session.UsageTreeSession, millions int) session.UsageTreeSession {
		n.Total.InputTokens = millions * 1_000_000
		return n
	}
	for _, tc := range []struct {
		name                    string
		tree                    []session.UsageTreeSession
		total, own, descendants string
	}{
		{"no usage", []session.UsageTreeSession{node("root", "")}, "0/0", "0/0", "0/0"},
		{"metered", []session.UsageTreeSession{node("root", "", metered)}, "5/5", "5/5", "0/0"},
		{"plan work is not spend", []session.UsageTreeSession{node("root", "", plan)}, "0/5", "0/5", "0/0"},
		{"receipt beats list price", []session.UsageTreeSession{node("root", "", reported(1, 1.25))}, "1.25/5", "1.25/5", "0/0"},
		{"receipt for an unpriced model", []session.UsageTreeSession{node("root", "", func() session.ModelUsage {
			r := reported(1, 1.25)
			r.Model = "mystery"
			return r
		}())}, "1.25/?+", "1.25/?+", "0/0"},
		{"a fully credited call still has a list price", []session.UsageTreeSession{node("root", "", reported(1, 0))}, "0/5", "0/5", "0/0"},
		{"unknown billing is not free", []session.UsageTreeSession{node("root", "", unknown)}, "?+/5", "?+/5", "0/0"},
		{"unknown beside plan is not free", []session.UsageTreeSession{node("root", "", plan, unknown)}, "?+/10", "?+/10", "0/0"},
		{"unknown beside metered", []session.UsageTreeSession{node("root", "", metered, unknown)}, "5+/10", "5+/10", "0/0"},
		{"unpriced metered model", []session.UsageTreeSession{node("root", "", row("mystery", 1, core.BillingMetered))}, "?+/?+", "?+/?+", "0/0"},
		{"unpriced plan model", []session.UsageTreeSession{node("root", "", row("mystery", 1, core.BillingSubscription))}, "0/?+", "0/?+", "0/0"},
		{"timing alone costs nothing", []session.UsageTreeSession{node("root", "", session.ModelUsage{Model: "mystery", Kind: session.ModelUsageMain, LLMMS: 10})}, "0/0", "0/0", "0/0"},
		{"before billing was recorded", []session.UsageTreeSession{node("root", "", old)}, "?+/5", "?+/5", "0/0"},
		{"old Bedrock turns are metered", []session.UsageTreeSession{onBedrock(node("root", "", old))}, "5/5", "5/5", "0/0"},
		{"old Bedrock helpers may be elsewhere", []session.UsageTreeSession{onBedrock(node("root", "", func() session.ModelUsage {
			r := old
			r.Kind = session.ModelUsageGuardian
			return r
		}()))}, "?+/5", "?+/5", "0/0"},
		{"recorded unknown stays unknown on Bedrock", []session.UsageTreeSession{onBedrock(node("root", "", unknown))}, "?+/5", "?+/5", "0/0"},
		{"unattributed tokens", []session.UsageTreeSession{withTotal(node("root", "", metered), 2)}, "5+/5+", "5+/5+", "0/0"},
		{"old delegate without rows", []session.UsageTreeSession{node("root", "", metered), withTotal(node("a", "root"), 2)}, "5+/15", "5/5", "?+/10"},
		{
			"nested tree of mixed billing",
			[]session.UsageTreeSession{
				node("root", "", metered), node("a", "root", plan), node("b", "root", metered, metered),
				node("a1", "a", reported(1, 2)), node("a11", "a1", plan),
			},
			"17/30", "5/5", "12/25",
		},
		{"terminal parent and its delegates are one spend", []session.UsageTreeSession{
			node("root", "", metered, delegated(old), delegated(old)), node("a", "root", metered), node("a1", "a", plan),
		}, "10/15", "5/5", "5/10"},
		{"nested terminal parents", []session.UsageTreeSession{
			node("root", "", metered, delegated(old), delegated(old)), node("a", "root", metered, delegated(old)), node("a1", "a", plan),
		}, "10/15", "5/5", "5/10"},
		{"deleted delegate survives on its parent", []session.UsageTreeSession{
			node("root", "", metered, delegated(metered), delegated(metered)), node("a", "root", metered),
		}, "15/15", "5/5", "10/10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Rollup("root", tc.tree)
			if dollars(got.Total) != tc.total || dollars(got.Own) != tc.own || dollars(got.Descendants) != tc.descendants {
				t.Errorf("total %s own %s descendants %s, want %s %s %s", dollars(got.Total), dollars(got.Own), dollars(got.Descendants), tc.total, tc.own, tc.descendants)
			}
			if len(got.Agents) != len(tc.tree) || dollars(got.Agents[0].Total) != tc.total {
				t.Errorf("agents = %+v", got.Agents)
			}
		})
	}
}

func TestRollupAgents(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	metered := row(pricedModel, 1, core.BillingMetered)
	got := Rollup("root", []session.UsageTreeSession{node("root", "", metered), node("a", "root", metered), node("b", "root", metered), node("a1", "a", metered)})
	var order string
	for _, a := range got.Agents {
		order += fmt.Sprintf("%s<%s@%d %s,%s ", a.SessionID, a.ParentSessionID, a.Depth, dollars(a.Own), dollars(a.Total))
	}
	if want := "root<@0 5/5,20/20 a<root@1 5/5,10/10 a1<a@2 5/5,5/5 b<root@1 5/5,5/5 "; order != want {
		t.Errorf("agents:\n got %s\nwant %s", order, want)
	}

	wide := []session.UsageTreeSession{node("root", "", metered)}
	for i := range maxAgents + 50 {
		wide = append(wide, node(fmt.Sprint(i), "root", metered))
	}
	if got := Rollup("root", wide); len(got.Agents) != maxAgents || !got.AgentsTruncated || math.Abs(*got.Total.Spend.USD-5*(maxAgents+51)) > 1e-6 {
		t.Errorf("wide tree: %d agents, truncated %t, %s", len(got.Agents), got.AgentsTruncated, dollars(got.Total))
	}

	loop := Rollup("root", []session.UsageTreeSession{node("root", "a", metered), node("a", "b", metered), node("b", "a", metered)})
	if dollars(loop.Total) != "5/5" {
		t.Errorf("cycle: %s", dollars(loop.Total))
	}
}

func TestHandle(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx := t.Context()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, s := range []session.Session{{ID: "root"}, {ID: "child", ParentID: "root"}, {ID: "grandchild", ParentID: "child", Archived: true}, {ID: "stranger"}} {
		s.Model = pricedModel
		if err := store.Create(ctx, &s); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordModelUsage(ctx, s.ID, row(pricedModel, 1, core.BillingMetered)); err != nil {
			t.Fatal(err)
		}
	}
	get := func(method, id string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		Handle(rr, httptest.NewRequest(method, "/", nil), &session.LoggingStore{Store: store}, id)
		return rr
	}
	for id, want := range map[string]string{"root": "15/15", "child": "10/10", "grandchild": "5/5"} {
		var report Report
		rr := get(http.MethodGet, id)
		if err := json.Unmarshal(rr.Body.Bytes(), &report); err != nil || rr.Code != http.StatusOK || report.SessionID != id || dollars(report.Total) != want {
			t.Errorf("%s: %d %s (%v), want %s", id, rr.Code, rr.Body, err, want)
		}
	}
	summary := get(http.MethodGet, "root")
	if bytes.Contains(summary.Body.Bytes(), []byte(`"agents`)) {
		t.Fatalf("unexpected breakdown: %s", summary.Body)
	}
	detail := httptest.NewRecorder()
	Handle(detail, httptest.NewRequest(http.MethodGet, "/?agents=1", nil), store, "root")
	var full, compact Report
	if json.Unmarshal(detail.Body.Bytes(), &full) != nil || len(full.Agents) != 3 || json.Unmarshal(summary.Body.Bytes(), &compact) != nil {
		t.Fatalf("detail response: %s", detail.Body)
	}
	full.Agents = nil
	if !reflect.DeepEqual(full, compact) {
		t.Fatal("opting into details changed cost totals")
	}
	if rr := get(http.MethodGet, "missing"); rr.Code != http.StatusNotFound {
		t.Errorf("missing session: %d", rr.Code)
	}
	if rr := get(http.MethodPost, "root"); rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", rr.Code)
	}
}

func TestEffectiveCost(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	plan := row(pricedModel, 1, core.BillingSubscription)
	old := row(pricedModel, 1, core.BillingUnknown)
	metered := row(pricedModel, 1, core.BillingMetered)
	missing := row("no-rate", 1, core.BillingSubscription)
	receipt := reported(1, 1.25)
	receiptNoRate := receipt
	receiptNoRate.Model = "no-rate"
	check := func(got APIValue, want float64, partial bool) {
		t.Helper()
		if got.Partial != partial || got.USD == nil || math.Abs(*got.USD-want) > 1e-8 {
			t.Fatalf("got %+v (%v), want %g partial=%v", got, got.Known(), want, partial)
		}
	}
	// Identical retail cost and metered spend can mask different effective costs.
	// Use each row's own receipt, not a ratio of the two headline totals.
	tree := []session.UsageTreeSession{node("root", "", plan, receipt, metered), node("child", "root", old), node("leaf", "child", receiptNoRate)}
	for _, details := range []bool{false, true} {
		report := rollupTree("root", tree, details)
		check(report.Own.Effective, 11.25, false)
		check(report.Descendants.Effective, 6.25, false)
		check(report.Total.Effective, 17.50, false)
		if dollars(report.Total) != "7.5+/20+" {
			t.Fatalf("changed spend or list value: %s", dollars(report.Total))
		}
		if details {
			check(report.Agents[1].Total.Effective, 6.25, false)
		}
	}
	total := func(rows ...session.ModelUsage) APIValue {
		return Rollup("root", []session.UsageTreeSession{node("root", "", rows...)}).Total.Effective
	}
	check(total(), 0, false)
	check(total(reported(1, 0)), 0, false)
	check(total(receiptNoRate), 1.25, false)
	check(total(missing, receiptNoRate), 1.25, true)
	check(total(plan, missing), 5, true)
	if unknown := total(missing); unknown.USD != nil || !unknown.Partial {
		t.Fatalf("unpriced plan: %+v", unknown)
	}
}
