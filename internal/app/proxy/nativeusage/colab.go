package nativeusage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// DecodeColab reads the account-wide /tun/m/ccu-info response. Colab reports a
// balance and current rate, not an allowance or a guaranteed depletion time.
func DecodeColab(body []byte) (Report, error) {
	var c struct {
		Balance *float64 `json:"currentBalance"`
		Rate    *float64 `json:"consumptionRateHourly"`
		Active  *int     `json:"assignmentsCount"`
	}
	body = bytes.TrimPrefix(body, []byte(")]}'\n"))
	if json.Unmarshal(body, &c) != nil || c.Balance == nil || c.Rate == nil || c.Active == nil || *c.Rate < 0 || *c.Active < 0 {
		return Report{}, errors.New("invalid Colab compute unit summary")
	}
	return Report{Groups: []Group{{Name: "Compute units", Windows: []Window{{
		Label: "Current", PercentUnknown: true,
		Detail: fmt.Sprintf("%.2f CU left · %.2f CU/hr · %d active", *c.Balance, *c.Rate, *c.Active),
	}}}}}, nil
}
