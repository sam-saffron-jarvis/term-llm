package nativeusage

import (
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestDecodeColab(t *testing.T) {
	for _, tt := range []struct{ body, detail string }{
		{")]}'\n" + `{"currentBalance":35.129,"consumptionRateHourly":8.9,"assignmentsCount":1,"extra":"ignore"}`, "35.13 CU left · 8.90 CU/hr · 1 active"},
		{`{"currentBalance":0,"consumptionRateHourly":0,"assignmentsCount":0}`, "0.00 CU left · 0.00 CU/hr · 0 active"},
	} {
		r, err := DecodeColab([]byte(tt.body))
		must.NoErr(t, err)
		w := r.Groups[0].Windows[0]
		if !w.PercentUnknown || w.Detail != tt.detail || w.ResetsAt != nil {
			t.Errorf("unexpected reading: %+v", w)
		}
	}
	for _, body := range []string{`{}`, `{"currentBalance":1,"assignmentsCount":0}`, `{"currentBalance":1,"consumptionRateHourly":-1,"assignmentsCount":0}`, `{"currentBalance":1,"consumptionRateHourly":0,"assignmentsCount":-1}`, `<html>denied</html>`} {
		if _, err := DecodeColab([]byte(body)); err == nil {
			t.Errorf("accepted invalid response: %s", body)
		}
	}
}
