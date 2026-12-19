package childlifecycle

// ReserveTurns is the lifecycle-only allowance once ordinary turns are spent.
const ReserveTurns = 4

// DefaultMaxTurns mirrors the engine's unexported default turn allowance.
const DefaultMaxTurns = 50

// Budget is the cumulative turn allowance of one delegated run.
type Budget struct {
	ordinary int
	reserve  int
}

func NewBudget(limit, used int) Budget {
	if limit <= 0 {
		limit = DefaultMaxTurns
	}
	remaining := limit - used
	if remaining < 0 {
		remaining = 0
	}
	return Budget{ordinary: remaining, reserve: ReserveTurns}
}

// Next reports the turn limit and whether the next barrier turn is restricted.
func (b *Budget) Next() (int, bool, bool) {
	if b.ordinary > 0 {
		return b.ordinary, false, true
	}
	if b.reserve <= 0 {
		return 0, true, false
	}
	return b.reserve, true, true
}

// Spend charges finished inference to the allowance.
func (b *Budget) Spend(turns int) {
	if turns <= 0 {
		return
	}
	if b.ordinary > 0 {
		if b.ordinary -= turns; b.ordinary < 0 {
			b.ordinary = 0
		}
		return
	}
	if b.reserve -= turns; b.reserve < 0 {
		b.reserve = 0
	}
}

// Charge reports what an attempt spent. A turn-limit failure with no reported
// usage charges that attempt's limit; other failures with no usage are free.
func Charge(turns, limit int, limitErr bool) int {
	if turns > 0 {
		return turns
	}
	if limitErr && limit > 0 {
		return limit
	}
	return 0
}
