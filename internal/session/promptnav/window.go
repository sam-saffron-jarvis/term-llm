package promptnav

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	// DefaultWindowBeforeTurns is the default count of turns loaded before an anchor prompt.
	DefaultWindowBeforeTurns = 4
	// DefaultWindowAfterTurns is the default count of turns loaded after an anchor prompt.
	DefaultWindowAfterTurns = 6
	// DefaultWindowStepTurns is the default turn batch size for directional edge loads.
	DefaultWindowStepTurns = 6
	// MaxWindowTurns is the hard ceiling on turns requested in one seeked window read.
	MaxWindowTurns = 16

	windowBatchSize   = 64
	windowProbeRowCap = 256
)

// WindowQuery selects one bounded, seeked slice of complete transcript turns.
// Exactly one of AnchorID, BeforeID, or AfterID must be positive.
type WindowQuery struct {
	AnchorID    int64
	BeforeID    int64
	AfterID     int64
	BeforeTurns int
	AfterTurns  int
	Turns       int
}

// WindowMeta reports revision coherence and edge cursors for a seeked turn window.
type WindowMeta struct {
	Rev           int64
	HasMoreBefore bool
	HasMoreAfter  bool
	NextBefore    int64
	NextAfter     int64
}

type windowScanRow struct {
	tuple          tuple
	role           core.Role
	compactionTail bool
	payloadBytes   int
	partsJSON      string
	textContent    string
	clientMsgID    string
}

type directionalScanResult struct {
	start          *tuple
	end            *tuple
	turnsCommitted int
	scannedRows    int
	scannedBytes   int
	hasMore        bool
	nextCursor     int64
}

// ClampWindowAnchorTurns clamps an optional before_turns/after_turns count to [0, MaxWindowTurns].
func ClampWindowAnchorTurns(value int) int {
	if value < 0 {
		return 0
	}
	if value > MaxWindowTurns {
		return MaxWindowTurns
	}
	return value
}

// NormalizeWindowStepTurns clamps an optional directional turns count to [1, MaxWindowTurns].
func NormalizeWindowStepTurns(value int) int {
	if value <= 0 {
		return DefaultWindowStepTurns
	}
	if value > MaxWindowTurns {
		return MaxWindowTurns
	}
	return value
}

// QueryWindowRows executes one bounded, revision-coherent seeked turn-window read
// inside a single read-only SQLite transaction without scanning full session history.
func QueryWindowRows(
	ctx context.Context,
	db *sql.DB,
	flags SchemaFlags,
	sessionID string,
	query WindowQuery,
	selectCols string,
	errNotFound error,
	scan func(*sql.Rows) error,
) (WindowMeta, error) {
	if err := validateWindowQuery(query); err != nil {
		return WindowMeta{}, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WindowMeta{}, fmt.Errorf("begin transcript window read: %w", err)
	}
	defer tx.Rollback()

	rev, err := readSessionRev(ctx, tx, sessionID, flags, errNotFound)
	if err != nil {
		return WindowMeta{}, err
	}

	var (
		meta       WindowMeta
		rangeStart *tuple
		rangeEnd   *tuple
	)
	meta.Rev = rev

	switch {
	case query.AnchorID > 0:
		rangeStart, rangeEnd, meta, err = resolveAnchorWindow(ctx, tx, flags, sessionID, rev, query)
	case query.BeforeID > 0:
		rangeStart, rangeEnd, meta, err = resolveBeforeWindow(ctx, tx, flags, sessionID, rev, query)
	default:
		rangeStart, rangeEnd, meta, err = resolveAfterWindow(ctx, tx, flags, sessionID, rev, query)
	}
	if err != nil {
		return WindowMeta{}, err
	}

	if rangeStart != nil && rangeEnd != nil {
		if err := streamWindowRange(ctx, tx, sessionID, selectCols, *rangeStart, *rangeEnd, scan); err != nil {
			return WindowMeta{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return WindowMeta{}, fmt.Errorf("commit transcript window read: %w", err)
	}
	return meta, nil
}

func validateWindowQuery(query WindowQuery) error {
	modes := 0
	if query.AnchorID > 0 {
		modes++
	}
	if query.BeforeID > 0 {
		modes++
	}
	if query.AfterID > 0 {
		modes++
	}
	if modes != 1 {
		return fmt.Errorf("exactly one of anchor, before, or after is required")
	}
	return nil
}

func streamWindowRange(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	selectCols string,
	start tuple,
	end tuple,
	scan func(*sql.Rows) error,
) error {
	rows, err := tx.QueryContext(ctx,
		"SELECT "+selectCols+" FROM messages WHERE session_id = ? AND role <> 'system' AND (sequence, id) >= (?, ?) AND (sequence, id) <= (?, ?) ORDER BY sequence ASC, id ASC",
		sessionID, start.seq, start.id, end.seq, end.id,
	)
	if err != nil {
		return fmt.Errorf("query transcript window: %w", err)
	}
	scanErr := scan(rows)
	closeErr := rows.Close()
	if scanErr != nil {
		return scanErr
	}
	if closeErr != nil {
		return fmt.Errorf("close transcript window: %w", closeErr)
	}
	return nil
}

func resolveAnchorWindow(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	rev int64,
	query WindowQuery,
) (*tuple, *tuple, WindowMeta, error) {
	meta := WindowMeta{Rev: rev}
	anchorStart, promptBytes, ok, err := validatePromptJumpAnchor(ctx, tx, flags, sessionID, query.AnchorID)
	if err != nil || !ok {
		return nil, nil, meta, err
	}
	anchorEnd, anchorRows, anchorBytes, err := scanPromptTurnEndWithUsage(ctx, tx, flags, sessionID, anchorStart, promptBytes)
	if err != nil {
		return nil, nil, meta, err
	}

	remRows := max(0, max(1, JumpMaxPhysicalRows)-anchorRows)
	remBytes := max(0, max(1, JumpMaxDecodedBytes)-anchorBytes)
	beforeTurns := ClampWindowAnchorTurns(query.BeforeTurns)
	afterTurns := ClampWindowAnchorTurns(query.AfterTurns)

	beforeRes, err := scanAnchorBeforeSide(ctx, tx, flags, sessionID, anchorStart, beforeTurns, afterTurns, remRows, remBytes)
	if err != nil {
		return nil, nil, meta, err
	}
	if !beforeRes.hasMore && beforeRes.turnsCommitted < beforeTurns && afterTurns > 0 {
		afterTurns = min(MaxWindowTurns, afterTurns+(beforeTurns-beforeRes.turnsCommitted))
	}

	afterRows := max(0, remRows-beforeRes.scannedRows)
	afterBytes := max(0, remBytes-beforeRes.scannedBytes)
	afterRes, err := scanAnchorAfterSide(ctx, tx, flags, sessionID, anchorEnd, afterTurns, afterRows, afterBytes)
	if err != nil {
		return nil, nil, meta, err
	}

	rangeStart := anchorStart
	if beforeRes.start != nil {
		rangeStart = *beforeRes.start
	}
	rangeEnd := anchorEnd
	if afterRes.end != nil {
		rangeEnd = *afterRes.end
	}

	meta.HasMoreBefore = beforeRes.hasMore
	if meta.HasMoreBefore {
		meta.NextBefore = beforeRes.nextCursor
		if meta.NextBefore == 0 {
			meta.NextBefore = rangeStart.id
		}
	}
	meta.HasMoreAfter = afterRes.hasMore
	if meta.HasMoreAfter {
		meta.NextAfter = afterRes.nextCursor
		if meta.NextAfter == 0 {
			meta.NextAfter = rangeEnd.id
		}
	}
	return &rangeStart, &rangeEnd, meta, nil
}

func scanAnchorBeforeSide(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	anchorStart tuple,
	beforeTurns int,
	afterTurns int,
	remRows int,
	remBytes int,
) (directionalScanResult, error) {
	if beforeTurns <= 0 || remRows <= 0 || remBytes <= 0 {
		hasMore, nextID, err := probeHasVisibleRow(ctx, tx, flags, sessionID, anchorStart, true)
		return directionalScanResult{hasMore: hasMore, nextCursor: nextID}, err
	}
	rowBudget := remRows
	byteBudget := remBytes
	if afterTurns > 0 {
		rowBudget = max(1, remRows/2)
		byteBudget = max(1, remBytes/2)
	}
	return scanTurnsBefore(ctx, tx, flags, sessionID, anchorStart, beforeTurns, rowBudget, byteBudget, false)
}

func scanAnchorAfterSide(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	anchorEnd tuple,
	afterTurns int,
	remRows int,
	remBytes int,
) (directionalScanResult, error) {
	if afterTurns <= 0 || remRows <= 0 || remBytes <= 0 {
		hasMore, nextID, err := probeHasVisibleRow(ctx, tx, flags, sessionID, anchorEnd, false)
		return directionalScanResult{hasMore: hasMore, nextCursor: nextID}, err
	}
	return scanTurnsAfter(ctx, tx, flags, sessionID, anchorEnd, afterTurns, remRows, remBytes, false)
}

func resolveBeforeWindow(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	rev int64,
	query WindowQuery,
) (*tuple, *tuple, WindowMeta, error) {
	cursor, _, err := resolveCursor(ctx, tx, sessionID, Query{BeforeID: query.BeforeID})
	if err != nil {
		return nil, nil, WindowMeta{}, err
	}
	turns := NormalizeWindowStepTurns(query.Turns)
	res, err := scanTurnsBefore(ctx, tx, flags, sessionID, *cursor, turns, max(1, JumpMaxPhysicalRows), max(1, JumpMaxDecodedBytes), true)
	if err != nil {
		return nil, nil, WindowMeta{}, err
	}
	meta := WindowMeta{Rev: rev, HasMoreBefore: res.hasMore}
	if meta.HasMoreBefore {
		meta.NextBefore = res.nextCursor
		if meta.NextBefore == 0 && res.start != nil {
			meta.NextBefore = res.start.id
		}
	}
	return res.start, res.end, meta, nil
}

func resolveAfterWindow(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	rev int64,
	query WindowQuery,
) (*tuple, *tuple, WindowMeta, error) {
	cursor, _, err := resolveCursor(ctx, tx, sessionID, Query{AfterID: query.AfterID})
	if err != nil {
		return nil, nil, WindowMeta{}, err
	}
	turns := NormalizeWindowStepTurns(query.Turns)
	res, err := scanTurnsAfter(ctx, tx, flags, sessionID, *cursor, turns, max(1, JumpMaxPhysicalRows), max(1, JumpMaxDecodedBytes), true)
	if err != nil {
		return nil, nil, WindowMeta{}, err
	}
	meta := WindowMeta{Rev: rev, HasMoreAfter: res.hasMore}
	if meta.HasMoreAfter {
		meta.NextAfter = res.nextCursor
		if meta.NextAfter == 0 && res.end != nil {
			meta.NextAfter = res.end.id
		}
	}
	return res.start, res.end, meta, nil
}

func streamDirectionalWindowBatch(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	cursor tuple,
	descending bool,
	fetchLimit int,
	eligible string,
	userByteCap int,
	nonUserByteCap int,
	visit func(windowScanRow) (keepGoing bool, err error),
) (int, error) {
	tailExpr, clientIDExpr := sqlExpressions(flags)
	cmpSQL := "(sequence, id) > (?, ?)"
	orderSQL := "ORDER BY sequence ASC, id ASC"
	if descending {
		cmpSQL = "(sequence, id) < (?, ?)"
		orderSQL = "ORDER BY sequence DESC, id DESC"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, sequence, role, `+tailExpr+`,
		       `+payloadColumns(eligible, clientIDExpr)+`
		FROM messages
		WHERE session_id = ? AND `+cmpSQL+`
		`+orderSQL+`
		LIMIT ?`, userByteCap, nonUserByteCap, sessionID, cursor.seq, cursor.id, fetchLimit)
	if err != nil {
		return 0, fmt.Errorf("scan transcript window batch: %w", err)
	}
	defer rows.Close()

	physicalRows := 0
	for rows.Next() {
		var (
			row     windowScanRow
			roleStr string
		)
		if err := rows.Scan(&row.tuple.id, &row.tuple.seq, &roleStr, &row.compactionTail, &row.payloadBytes, &row.partsJSON, &row.textContent, &row.clientMsgID); err != nil {
			return physicalRows, fmt.Errorf("scan transcript window row: %w", err)
		}
		physicalRows++
		row.role = core.Role(roleStr)
		keepGoing, err := visit(row)
		if err != nil {
			return physicalRows, err
		}
		if !keepGoing {
			return physicalRows, nil
		}
	}
	if err := rows.Err(); err != nil {
		return physicalRows, fmt.Errorf("iterate transcript window batch: %w", err)
	}
	return physicalRows, nil
}

type beforeTurnState struct {
	committedStart *tuple
	committedEnd   *tuple
	pendingStart   *tuple
	pendingEnd     *tuple
	turnsCommitted int
	totalBytes     int
	scannedRows    int
	lastScanned    tuple
	lastHidden     tuple
	checkingMore   bool
	moreKnown      bool
	hasMore        bool
	moreCursor     int64
	probeScanned   int
	probeBytes     int
}

func scanTurnsBefore(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	cursor tuple,
	maxTurns int,
	rowBudget int,
	byteBudget int,
	mustProduceOne bool,
) (directionalScanResult, error) {
	singleMax := effectiveSinglePromptLimit(byteBudget)
	state := beforeTurnState{lastScanned: cursor, lastHidden: cursor}
	probeByteCap := max(1, JumpMaxDecodedBytes)

	for state.scannedRows < rowBudget || state.checkingMore {
		if state.checkingMore {
			if state.moreKnown {
				return beforeCompletedResult(&state), nil
			}
			hasMore, nextID, err := probeHasVisibleRowWithBudget(
				ctx, tx, flags, sessionID, state.lastScanned, *state.committedStart, true,
				windowProbeRowCap-state.probeScanned, probeByteCap-state.probeBytes,
			)
			if err != nil {
				return directionalScanResult{}, err
			}
			state.hasMore = hasMore
			state.moreCursor = nextID
			state.moreKnown = true
			return beforeCompletedResult(&state), nil
		}

		fetchLimit := min(windowBatchSize, rowBudget-state.scannedRows)
		remBytes := max(0, byteBudget-state.totalBytes)
		userCap := min(singleMax, remBytes)
		hitCap := false

		physicalRows, err := streamDirectionalWindowBatch(
			ctx, tx, flags, sessionID, state.lastScanned, true, fetchLimit,
			"role <> 'system'", userCap, remBytes,
			func(row windowScanRow) (bool, error) {
				if state.checkingMore {
					return stepInStreamBeforeProbe(&state, row, singleMax, probeByteCap)
				}
				reachedTurns, capHit, stepErr := stepBeforeRow(&state, row, maxTurns, singleMax, byteBudget)
				if stepErr != nil {
					return false, stepErr
				}
				if capHit {
					hitCap = true
					return false, nil
				}
				if reachedTurns {
					state.checkingMore = true
				}
				return true, nil
			},
		)
		if err != nil {
			return directionalScanResult{}, err
		}
		if hitCap {
			return finishBeforeCap(&state, true, mustProduceOne)
		}
		if state.checkingMore {
			if state.moreKnown {
				return beforeCompletedResult(&state), nil
			}
			if physicalRows < fetchLimit {
				state.hasMore = false
				state.moreKnown = true
				return beforeCompletedResult(&state), nil
			}
			continue
		}
		if physicalRows < fetchLimit {
			if state.pendingStart != nil {
				state.committedStart = state.pendingStart
				if state.committedEnd == nil {
					state.committedEnd = state.pendingEnd
				}
			}
			return directionalScanResult{
				start:          state.committedStart,
				end:            state.committedEnd,
				turnsCommitted: state.turnsCommitted,
				scannedRows:    state.scannedRows,
				scannedBytes:   state.totalBytes,
				hasMore:        false,
			}, nil
		}
	}
	return finishBeforeCap(&state, false, mustProduceOne)
}

func beforeCompletedResult(state *beforeTurnState) directionalScanResult {
	return directionalScanResult{
		start:          state.committedStart,
		end:            state.committedEnd,
		turnsCommitted: state.turnsCommitted,
		scannedRows:    state.scannedRows,
		scannedBytes:   state.totalBytes,
		hasMore:        state.hasMore,
		nextCursor:     state.moreCursor,
	}
}

func stepInStreamBeforeProbe(state *beforeTurnState, row windowScanRow, singleMax, probeByteCap int) (bool, error) {
	state.probeScanned++
	state.lastScanned = row.tuple
	if row.role == core.RoleSystem {
		return checkBeforeProbeCap(state), nil
	}
	if row.role != core.RoleUser && row.role != core.RoleDeveloper {
		state.hasMore = true
		state.moreCursor = state.committedStart.id
		state.moreKnown = true
		return false, nil
	}
	if rowExceedsBudget(row, state.probeBytes, singleMax, probeByteCap) || row.partsJSON == "" {
		state.hasMore = true
		state.moreCursor = state.committedStart.id
		state.moreKnown = true
		return false, nil
	}
	state.probeBytes += row.payloadBytes
	hidden, err := rowHiddenFromTranscript(row.role, row.partsJSON, row.textContent, row.clientMsgID)
	if err != nil {
		return false, err
	}
	if !hidden {
		state.hasMore = true
		state.moreCursor = state.committedStart.id
		state.moreKnown = true
		return false, nil
	}
	return checkBeforeProbeCap(state), nil
}

func checkBeforeProbeCap(state *beforeTurnState) bool {
	if state.probeScanned >= windowProbeRowCap {
		state.hasMore = true
		state.moreCursor = state.lastScanned.id
		state.moreKnown = true
		return false
	}
	return true
}

func stepBeforeRow(state *beforeTurnState, row windowScanRow, maxTurns, singleMax, byteBudget int) (stop bool, hitCap bool, err error) {
	state.scannedRows++
	state.lastScanned = row.tuple
	if row.role == core.RoleSystem {
		if state.committedStart == nil && state.pendingStart == nil {
			state.lastHidden = row.tuple
		}
		return false, false, nil
	}
	if rowExceedsBudget(row, state.totalBytes, singleMax, byteBudget) {
		return false, true, nil
	}
	hidden, err := rowHiddenFromTranscript(row.role, row.partsJSON, row.textContent, row.clientMsgID)
	if err != nil {
		return false, false, err
	}
	if hidden {
		if state.committedStart == nil && state.pendingStart == nil {
			state.lastHidden = row.tuple
		}
		return false, false, nil
	}
	state.totalBytes += row.payloadBytes
	t := row.tuple
	if state.pendingEnd == nil {
		state.pendingEnd = &t
	}
	state.pendingStart = &t
	if row.role == core.RoleUser {
		state.committedStart = state.pendingStart
		if state.committedEnd == nil {
			state.committedEnd = state.pendingEnd
		}
		state.pendingStart = nil
		state.pendingEnd = nil
		if !row.compactionTail {
			state.turnsCommitted++
			if state.turnsCommitted >= maxTurns {
				return true, false, nil
			}
		}
	}
	return false, false, nil
}

func finishBeforeCap(state *beforeTurnState, hitByteCap, mustProduceOne bool) (directionalScanResult, error) {
	if state.committedStart != nil {
		return directionalScanResult{
			start:          state.committedStart,
			end:            state.committedEnd,
			turnsCommitted: state.turnsCommitted,
			scannedRows:    state.scannedRows,
			scannedBytes:   state.totalBytes,
			hasMore:        true,
			nextCursor:     state.committedStart.id,
		}, nil
	}
	if (state.pendingStart != nil || hitByteCap) && mustProduceOne {
		return directionalScanResult{}, ErrTurnTooLarge
	}
	return directionalScanResult{
		scannedRows:  state.scannedRows,
		scannedBytes: state.totalBytes,
		hasMore:      true,
		nextCursor:   state.lastHidden.id,
	}, nil
}

type afterTurnState struct {
	rangeStart     *tuple
	committedEnd   *tuple
	currentTurnEnd *tuple
	inTurn         bool
	currentVisible bool
	turnsCommitted int
	totalBytes     int
	scannedRows    int
	lastScanned    tuple
	lastHidden     tuple
}

func scanTurnsAfter(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	cursor tuple,
	maxTurns int,
	rowBudget int,
	byteBudget int,
	mustProduceOne bool,
) (directionalScanResult, error) {
	singleMax := effectiveSinglePromptLimit(byteBudget)
	state := afterTurnState{lastScanned: cursor, lastHidden: cursor}

	for state.scannedRows < rowBudget {
		fetchLimit := min(windowBatchSize, rowBudget-state.scannedRows)
		remBytes := max(0, byteBudget-state.totalBytes)
		stopped := false
		hitCap := false

		physicalRows, err := streamDirectionalWindowBatch(
			ctx, tx, flags, sessionID, state.lastScanned, false, fetchLimit,
			"role <> 'system'", singleMax, remBytes,
			func(row windowScanRow) (bool, error) {
				stop, capHit, stepErr := stepAfterRow(&state, row, maxTurns, singleMax, byteBudget)
				if stepErr != nil {
					return false, stepErr
				}
				if stop {
					stopped = true
					return false, nil
				}
				if capHit {
					hitCap = true
					return false, nil
				}
				return true, nil
			},
		)
		if err != nil {
			return directionalScanResult{}, err
		}
		if stopped {
			return directionalScanResult{
				start:          state.rangeStart,
				end:            state.committedEnd,
				turnsCommitted: state.turnsCommitted,
				scannedRows:    state.scannedRows,
				scannedBytes:   state.totalBytes,
				hasMore:        true,
				nextCursor:     state.committedEnd.id,
			}, nil
		}
		if hitCap {
			return finishAfterCap(&state, true, mustProduceOne)
		}
		if physicalRows < fetchLimit {
			if state.inTurn && state.currentTurnEnd != nil {
				state.committedEnd = state.currentTurnEnd
				if state.currentVisible {
					state.turnsCommitted++
				}
			}
			return directionalScanResult{
				start:          state.rangeStart,
				end:            state.committedEnd,
				turnsCommitted: state.turnsCommitted,
				scannedRows:    state.scannedRows,
				scannedBytes:   state.totalBytes,
				hasMore:        false,
			}, nil
		}
	}
	return finishAfterCap(&state, false, mustProduceOne)
}

func stepAfterRow(state *afterTurnState, row windowScanRow, maxTurns, singleMax, byteBudget int) (stop bool, hitCap bool, err error) {
	state.scannedRows++
	state.lastScanned = row.tuple
	if row.role == core.RoleSystem {
		if !state.inTurn && state.committedEnd == nil {
			state.lastHidden = row.tuple
		}
		return false, false, nil
	}
	if row.role == core.RoleUser && row.payloadBytes > singleMax {
		// Mirror jump.go: stop conservatively before an uninspectable user row.
		if state.inTurn && state.currentTurnEnd != nil {
			state.committedEnd = state.currentTurnEnd
			if state.currentVisible {
				state.turnsCommitted++
			}
			return true, false, nil
		}
		return false, true, nil
	}
	overByteBudget := row.payloadBytes > byteBudget || state.totalBytes+row.payloadBytes > byteBudget
	if overByteBudget && row.role != core.RoleUser {
		return false, true, nil
	}
	hidden, err := rowHiddenFromTranscript(row.role, row.partsJSON, row.textContent, row.clientMsgID)
	if err != nil {
		return false, false, err
	}
	if hidden {
		if !state.inTurn && state.committedEnd == nil {
			state.lastHidden = row.tuple
		}
		return false, false, nil
	}
	t := row.tuple
	if row.role == core.RoleUser && state.inTurn {
		state.committedEnd = state.currentTurnEnd
		if state.currentVisible {
			state.turnsCommitted++
		}
		if (state.turnsCommitted >= maxTurns && !row.compactionTail) || overByteBudget {
			return true, false, nil
		}
		state.currentTurnEnd = &t
		state.currentVisible = !row.compactionTail
		state.totalBytes += row.payloadBytes
		return false, false, nil
	}
	if overByteBudget {
		return false, true, nil
	}
	state.totalBytes += row.payloadBytes
	if state.rangeStart == nil {
		state.rangeStart = &t
	}
	state.inTurn = true
	if !row.compactionTail {
		state.currentVisible = true
	}
	state.currentTurnEnd = &t
	return false, false, nil
}

func finishAfterCap(state *afterTurnState, hitByteCap, mustProduceOne bool) (directionalScanResult, error) {
	if state.committedEnd != nil {
		return directionalScanResult{
			start:          state.rangeStart,
			end:            state.committedEnd,
			turnsCommitted: state.turnsCommitted,
			scannedRows:    state.scannedRows,
			scannedBytes:   state.totalBytes,
			hasMore:        true,
			nextCursor:     state.committedEnd.id,
		}, nil
	}
	if (state.inTurn || hitByteCap) && mustProduceOne {
		return directionalScanResult{}, ErrTurnTooLarge
	}
	return directionalScanResult{
		scannedRows:  state.scannedRows,
		scannedBytes: state.totalBytes,
		hasMore:      true,
		nextCursor:   state.lastHidden.id,
	}, nil
}

func rowExceedsBudget(row windowScanRow, totalBytes, singleMax, byteBudget int) bool {
	if row.role == core.RoleUser && row.payloadBytes > singleMax {
		return true
	}
	return row.payloadBytes > byteBudget || totalBytes+row.payloadBytes > byteBudget
}

func probeHasVisibleRow(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	bound tuple,
	before bool,
) (bool, int64, error) {
	return probeHasVisibleRowWithBudget(ctx, tx, flags, sessionID, bound, bound, before, windowProbeRowCap, max(1, JumpMaxDecodedBytes))
}

func probeHasVisibleRowWithBudget(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	startCursor tuple,
	bound tuple,
	before bool,
	rowBudget int,
	byteBudget int,
) (bool, int64, error) {
	if rowBudget <= 0 || byteBudget <= 0 {
		return true, bound.id, nil
	}
	singleMax := effectiveSinglePromptLimit(byteBudget)
	scanned := 0
	consumedBytes := 0
	cursor := startCursor
	found := false
	nextID := int64(0)

	for scanned < rowBudget && !found {
		fetchLimit := min(windowBatchSize, rowBudget-scanned)
		remBytes := max(0, byteBudget-consumedBytes)
		userCap := min(singleMax, remBytes)

		physicalRows, err := streamDirectionalWindowBatch(
			ctx, tx, flags, sessionID, cursor, before, fetchLimit,
			"role IN ('user', 'developer')", userCap, remBytes,
			func(row windowScanRow) (bool, error) {
				scanned++
				cursor = row.tuple
				if row.role == core.RoleSystem {
					return true, nil
				}
				// assistant, tool, and event rows are always visible without loading parts.
				if row.role != core.RoleUser && row.role != core.RoleDeveloper {
					found = true
					nextID = bound.id
					return false, nil
				}
				if rowExceedsBudget(row, consumedBytes, singleMax, byteBudget) || row.partsJSON == "" {
					found = true
					nextID = bound.id
					return false, nil
				}
				consumedBytes += row.payloadBytes
				hidden, err := rowHiddenFromTranscript(row.role, row.partsJSON, row.textContent, row.clientMsgID)
				if err != nil {
					return false, err
				}
				if !hidden {
					found = true
					nextID = bound.id
					return false, nil
				}
				return true, nil
			},
		)
		if err != nil {
			return false, 0, err
		}
		if found {
			return true, nextID, nil
		}
		if physicalRows < fetchLimit {
			return false, 0, nil
		}
	}
	return true, cursor.id, nil
}
