package costs

import (
	"fmt"
	"math/big"
	"sort"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/routeconfig"
)

// ValidateMoneySettings returns the billing location so a published policy can
// keep using the exact calendar that passed validation, without reloading tzdata.
func ValidateMoneySettings(s routeconfig.MoneySettings) (*time.Location, error) {
	loc, err := time.LoadLocation(s.Timezone) // empty means UTC
	if err != nil {
		return nil, fmt.Errorf("money timezone: %w", err)
	}
	if b := s.Budget; b != nil && (!pricing.ValidCurrency(b.Currency) || b.LimitMicros < 0 || b.LimitMicros > pricing.MaxMoneyMicros) {
		return nil, fmt.Errorf("invalid warning budget")
	}
	if err := pricing.ValidateMoneyRates(s.Rates); err != nil {
		return nil, err
	}
	return loc, nil
}

type MoneyTotal struct {
	Currency  string             `json:"currency"`
	Charged   int64              `json:"charged_micros"`
	Estimated int64              `json:"estimated_micros"`
	Floor     int64              `json:"floor_micros"`
	Total     int64              `json:"total_micros"`
	Qualifier string             `json:"qualifier"`
	Sources   []MoneyPriceSource `json:"sources"`
}
type MoneyPriceSource struct {
	Source string `json:"source"`
	AsOf   string `json:"asof"`
	Kind   string `json:"kind"`
}
type MoneyPeriod struct {
	// Counterfactual plan estimates never contribute to Totals or budgets.
	APIEquivalentTotals   []MoneyTotal `json:"api_equivalent_totals,omitempty"`
	APIEquivalentCovered  int          `json:"api_equivalent_covered"`
	APIEquivalentUnpriced int          `json:"api_equivalent_unpriced"`
	PlanUnmeasured        int          `json:"plan_unmeasured"`
	Totals                []MoneyTotal `json:"totals"`
	Requests              int          `json:"requests"`
	Included              int          `json:"included"`
	Local                 int          `json:"local"`
	Unpriced              int          `json:"unpriced"`
	Unmeasured            int          `json:"unmeasured"`
	Unspecified           int          `json:"unspecified"`
	NoChargeExpected      int          `json:"no_charge_expected"`
}
type MoneyBreakdown struct {
	Name   string      `json:"name"`
	Paused bool        `json:"paused"`
	Period MoneyPeriod `json:"period"`
}
type MoneyBudgetStatus struct {
	Currency        string `json:"currency"`
	LimitMicros     int64  `json:"limit_micros"`
	RemainingMicros int64  `json:"remaining_micros"`
	UsedPercent     int    `json:"used_percent"`
	WarningOnly     bool   `json:"warning_only"`
	Incomplete      bool   `json:"incomplete"`
}
type MoneySummary struct {
	AsOf       time.Time          `json:"asof"`
	Timezone   string             `json:"timezone"`
	MonthLabel string             `json:"month_label"`
	Month      MoneyPeriod        `json:"month"`
	Today      MoneyPeriod        `json:"today"`
	Budget     *MoneyBudgetStatus `json:"budget,omitempty"`
	Devices    []MoneyBreakdown   `json:"devices"`
	Apps       []MoneyBreakdown   `json:"apps"`
	Providers  []MoneyBreakdown   `json:"providers"`
}

// BuildMoneySummary summarizes all supplied frozen rows for this calendar month.
// Caller must supply complete history (or durable rollup equivalents), not a
// paginated or retention-truncated request list. Unknown, corrupt and overflowing
// evidence remains unmeasured, never zero. Future rows are excluded; timezone defaults UTC.
func BuildMoneySummary(now time.Time, settings routeconfig.MoneySettings, records []moneytimeline.MoneyRecord) (MoneySummary, error) {
	builder, err := NewMoneySummaryBuilder(now, settings)
	if err != nil {
		return MoneySummary{}, err
	}
	for _, record := range records {
		if err := builder.Add(record); err != nil {
			return MoneySummary{}, err
		}
	}
	return builder.Finish(), nil
}

// MoneySummaryBuilder accumulates one calendar month. The store feeds it directly
// from SQL rows. Memory is proportional to attribution groups and price sources,
// not monthly request count.
type MoneySummaryBuilder struct {
	summary           MoneySummary
	settings          routeconfig.MoneySettings
	now, month, today time.Time
	groups            []map[string]*MoneyBreakdown
}

// NewMoneySummaryBuilder starts a summary of the calendar month containing now.
func NewMoneySummaryBuilder(now time.Time, settings routeconfig.MoneySettings) (*MoneySummaryBuilder, error) {
	loc, err := ValidateMoneySettings(settings)
	if err != nil {
		return nil, err
	}
	zone := loc.String()
	local := now.In(loc)
	month, _ := moneytimeline.BillingPeriod(local, "month")
	today, _ := moneytimeline.BillingPeriod(local, "day")
	return &MoneySummaryBuilder{
		now: now, settings: settings,
		month:   month,
		today:   today,
		summary: MoneySummary{AsOf: now, Timezone: zone, MonthLabel: local.Format("January 2006"), Month: emptyMoneyPeriod(), Today: emptyMoneyPeriod(), Devices: []MoneyBreakdown{}, Apps: []MoneyBreakdown{}, Providers: []MoneyBreakdown{}},
		groups:  []map[string]*MoneyBreakdown{{}, {}, {}},
	}, nil
}

// MonthStart is the earliest time the summary counts.
func (b *MoneySummaryBuilder) MonthStart() time.Time { return b.month }

// Add counts one record. It ignores records outside the month so far.
func (b *MoneySummaryBuilder) Add(r moneytimeline.MoneyRecord) error {
	if r.Started.Before(b.month) || r.Started.After(b.now) {
		return nil
	}
	if err := addMoneyRecord(&b.summary.Month, r.Money); err != nil {
		return err
	}
	if !r.Started.Before(b.today) {
		if err := addMoneyRecord(&b.summary.Today, r.Money); err != nil {
			return err
		}
	}
	return addMoneyBreakdowns(b.groups, r)
}

// Finish returns the completed summary.
func (b *MoneySummaryBuilder) Finish() MoneySummary {
	s := &b.summary
	finalizeMoneyPeriod(&s.Month)
	finalizeMoneyPeriod(&s.Today)
	lists := []*[]MoneyBreakdown{&s.Devices, &s.Apps, &s.Providers}
	for i, group := range b.groups {
		keys := make([]string, 0, len(group))
		for key := range group {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			row := group[key]
			finalizeMoneyPeriod(&row.Period)
			*lists[i] = append(*lists[i], *row)
		}
	}
	if b.settings.Budget != nil {
		s.Budget = buildMoneyBudget(*b.settings.Budget, s.Month)
	}
	return *s
}
func addMoneyBreakdowns(groups []map[string]*MoneyBreakdown, r moneytimeline.MoneyRecord) error {
	deviceKey := r.DeviceID
	if deviceKey == "" {
		deviceKey = r.Device
	}
	names := []string{r.Device, r.App, r.Provider}
	keys := []string{deviceKey, r.App, r.Provider}
	for i, g := range groups {
		key := keys[i]
		name := names[i]
		if name == "" {
			name = "Not specified"
		}
		row := g[key]
		if row == nil {
			row = &MoneyBreakdown{Name: name, Period: emptyMoneyPeriod()}
			g[key] = row
		}
		if i == 0 {
			row.Paused = row.Paused || r.Paused
		}
		if err := addMoneyRecord(&row.Period, r.Money); err != nil {
			return err
		}
	}
	return nil
}
func buildMoneyBudget(b routeconfig.MoneyBudget, month MoneyPeriod) *MoneyBudgetStatus {
	var spent int64
	for _, t := range month.Totals {
		if t.Currency == b.Currency {
			spent = t.Total
		}
	}
	percent := 0
	if b.LimitMicros > 0 { // Bound before multiplying; no integer overflow.
		if spent >= b.LimitMicros {
			percent = 100
		} else {
			ratio := new(big.Int).Mul(big.NewInt(spent), big.NewInt(100))
			ratio.Div(ratio, big.NewInt(b.LimitMicros))
			percent = int(ratio.Int64())
		}
	} else if spent > 0 {
		percent = 100
	}
	result := &MoneyBudgetStatus{Currency: b.Currency, LimitMicros: b.LimitMicros, RemainingMicros: b.LimitMicros - spent, UsedPercent: percent, WarningOnly: true, Incomplete: moneyUnknown(month) > 0 || month.PlanUnmeasured > 0}
	for _, t := range month.Totals {
		if t.Currency != b.Currency || t.Qualifier == "at_least" {
			result.Incomplete = true
		}
	}

	return result
}
func emptyMoneyPeriod() MoneyPeriod  { return MoneyPeriod{Totals: []MoneyTotal{}} }
func moneyUnknown(p MoneyPeriod) int { return p.Unpriced + p.Unmeasured + p.Unspecified }
func finalizeMoneyPeriod(p *MoneyPeriod) {
	finalizeAPIEquivalentTotals(p)
	sort.Slice(p.Totals, func(i, j int) bool { return p.Totals[i].Currency < p.Totals[j].Currency })
	for i := range p.Totals {
		t := &p.Totals[i]
		t.Qualifier = "charged"
		if t.Estimated > 0 {
			t.Qualifier = "about"
		}
		if t.Floor > 0 || moneyUnknown(*p) > 0 {
			t.Qualifier = "at_least"
		}
		// Zero-valued estimates still carry their estimate qualifier.
		for _, source := range t.Sources {
			if source.Kind == "estimated_floor" {
				t.Qualifier = "at_least"
			} else if source.Kind == "estimated" && t.Qualifier == "charged" {
				t.Qualifier = "about"
			}
		}
	}
}
func addMoneyRecord(p *MoneyPeriod, m pricing.Money) error {
	p.Requests++
	if m.Billing == "unspecified" && m.Kind == "unmeasured" {
		p.Unmeasured++
		return nil
	}
	if m.Kind == "no_charge_expected" {
		p.NoChargeExpected++
		return nil
	}
	// Recheck billing at aggregation so even an invalid legacy snapshot cannot
	// turn a subscription's API equivalent into a charge.
	switch m.Billing {
	case "plan":
		addAPIEquivalent(p, m.APIEquivalent)
		if m.Kind == "included" {
			p.Included++
		} else {
			p.PlanUnmeasured++
		}
		return nil
	case "local":
		p.Local++
		return nil
	case "pay_as_you_go":
	default:
		p.Unspecified++
		return nil
	}
	switch m.Kind {
	case "unpriced":
		p.Unpriced++
		return nil
	case "charged", "estimated", "estimated_floor":
	default:
		p.Unmeasured++
		return nil
	}
	if !addMoneyTotal(&p.Totals, m) {
		p.Unmeasured++
	}
	return nil
}

// addMoneyTotal validates frozen monetary evidence before accumulating it. The
// caller owns coverage accounting and chooses actual vs counterfactual totals.
func addMoneyTotal(totals *[]MoneyTotal, m pricing.Money) bool {
	if m.Amount == nil || *m.Amount < 0 || *m.Amount > pricing.MaxMoneyMicros || !pricing.ValidMoneyMetadata(m.Currency, m.Source, m.AsOf) {
		return false
	}
	index := -1
	for i := range *totals {
		if (*totals)[i].Currency == m.Currency {
			index = i
			break
		}
	}
	if index < 0 {
		*totals = append(*totals, MoneyTotal{Currency: m.Currency, Sources: []MoneyPriceSource{}})
		index = len(*totals) - 1
	}
	t := &(*totals)[index]
	if t.Total > pricing.MaxMoneyMicros-*m.Amount {
		return false
	}
	t.Total += *m.Amount
	switch m.Kind {
	case "charged":
		t.Charged += *m.Amount
	case "estimated":
		t.Estimated += *m.Amount
	case "estimated_floor":
		t.Floor += *m.Amount
	}
	source := MoneyPriceSource{Source: m.Source, AsOf: m.AsOf, Kind: m.Kind}
	for _, s := range t.Sources {
		if s == source {
			return true
		}
	}
	t.Sources = append(t.Sources, source)
	return true
}
