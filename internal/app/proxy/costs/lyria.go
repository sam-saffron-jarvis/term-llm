package costs

import (
	"net/http"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

// Interactions must not fall through to token rate cards, even if Google
// reported counters. The only supported estimate is one evidenced Lyria song.
func interactionsMoney(rec *requesthistory.Record, in pricing.MoneyInput) *pricing.Money {
	if rec.Usage == nil || rec.Usage.Protocol != usagetap.GeminiInteractions {
		return nil
	}
	money := pricing.CalculateMoney(in, nil)
	if money.Billing != "pay_as_you_go" || in.RefusedBeforeDispatch {
		return &money
	}
	u := rec.Usage.Usage
	if !u.LyriaCompleted || rec.Outcome != "complete" || rec.Status < http.StatusOK || rec.Status >= 300 || u.Ambiguous {
		money.Reason = "No confirmed single completed Lyria audio output from the Google Gemini API."
		return &money
	}
	if requested := rec.RequestMeta; requested != nil {
		if requested.Model != "" && requested.Model != u.Model {
			money.Reason = "The requested and served models differ; no Lyria price was selected."
			return &money
		}
		if requested.State == "invalid" {
			money.Reason = "The Interactions request settings could not be verified."
			return &money
		}
		if (requested.Background != nil && *requested.Background) || (requested.Stream != nil && *requested.Stream) {
			money.Reason = "Background and streamed Interactions are not priced by this observer."
			return &money
		}
		if requested.ServiceTier != "" && requested.ServiceTier != "standard" {
			money.Reason = "No published per-song rate for the requested service tier."
			return &money
		}
	}
	if estimate := pricing.EstimatedLyriaSong(u.Model); estimate != nil {
		return estimate
	}
	money.Kind, money.Reason = "unpriced", "No published per-song rate for the served model; Interactions is not priced by tokens."
	return &money
}
