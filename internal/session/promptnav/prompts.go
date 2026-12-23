package promptnav

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
)

const (
	// DefaultLimit is the default page size for bounded visible user prompt lookups.
	DefaultLimit = 200
	// MaxLimit is the hard ceiling for one prompt-index page.
	MaxLimit = 250
	// SnippetMaxRunes bounds each human-visible prompt snippet.
	SnippetMaxRunes = 120

	defaultPagePhysicalScanCap  = 4096
	defaultCountPhysicalScanCap = 10_000
	defaultSinglePromptMaxBytes = 4 << 20  // 4 MiB
	defaultPageMaxDecodedBytes  = 16 << 20 // 16 MiB
	defaultCountMaxDecodedBytes = 16 << 20 // 16 MiB
	defaultJumpMaxPhysicalRows  = 2048
	defaultJumpMaxDecodedBytes  = 16 << 20 // 16 MiB
	sqlBatchSize                = 256
)

// Package-level ceilings allow tests to exercise physical-row and byte budgets cleanly.
var (
	PageScanCap          = defaultPagePhysicalScanCap
	CountScanCap         = defaultCountPhysicalScanCap
	SinglePromptMaxBytes = defaultSinglePromptMaxBytes
	PageMaxDecodedBytes  = defaultPageMaxDecodedBytes
	CountMaxDecodedBytes = defaultCountMaxDecodedBytes
	JumpMaxPhysicalRows  = defaultJumpMaxPhysicalRows
	JumpMaxDecodedBytes  = defaultJumpMaxDecodedBytes
)

var (
	// ErrCursorNotFound reports that a before/after prompt cursor does not resolve.
	ErrCursorNotFound = errors.New("transcript prompt cursor not found")
	// ErrTurnTooLarge reports that a jumped turn exceeds bounded physical-row or byte limits.
	ErrTurnTooLarge = errors.New("transcript turn exceeds bounded jump limit")
)

// SchemaFlags describes optional columns available on the messages/sessions tables.
type SchemaFlags struct {
	HasTranscriptRev         bool
	HasMessageCompactionTail bool
	HasMessageClientID       bool
}

// Query selects one bounded, chronological page of visible user prompts.
type Query struct {
	Limit    int
	BeforeID int64
	AfterID  int64
}

// Item is one compact, human-visible user prompt entry.
type Item struct {
	ID        int64
	Seq       int
	Ordinal   *int64
	Snippet   string
	CreatedAt time.Time
}

// Page is one revision-coherent, hard-bounded prompt page.
// When TotalExact is false, Total, Omitted, and per-item Ordinal values are nil
// rather than returning a silent capped count.
type Page struct {
	Rev           int64
	Prompts       []Item
	Total         *int64
	TotalExact    bool
	Omitted       *int64
	HasMore       bool
	HasMoreBefore bool
	HasMoreAfter  bool
	NextBefore    int64
	NextAfter     int64
}

// Reader is an optional Store capability for bounded, revision-coherent
// reads of visible user prompts.
type Reader interface {
	GetTranscriptPrompts(ctx context.Context, sessionID string, query Query) (Page, error)
}

// NormalizeLimit clamps a requested page size to the hard cap.
func NormalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultLimit
	}
	if limit > MaxLimit {
		return MaxLimit
	}
	return limit
}

// RowHasDisplayBody reports whether a persisted row carries any human-visible
// display body for transcript index EmptyBody flagging.
func RowHasDisplayBody(role core.Role, parts []core.Part, planToolCalls map[string]bool) bool {
	if role == core.RoleEvent {
		msg := core.Message{Role: role, Parts: parts}
		if _, ok := core.ParseModelSwapMarker(msg); ok {
			return true
		}
		if _, ok := llm.ParseRunErrorMarker(msg); ok {
			return true
		}
	}
	for _, part := range parts {
		switch part.Type {
		case core.PartText:
			if part.Text != "" {
				return true
			}
		case core.PartImage:
			return true
		case core.PartSkillActivation:
			if role == core.RoleEvent && part.SkillActivation != nil {
				return true
			}
		case core.PartToolActivity:
			if part.ToolActivity != nil {
				return true
			}
		case core.PartToolCall:
			if part.ToolCall != nil {
				return true
			}
		case core.PartToolResult:
			if part.ToolResult != nil && (part.ToolResult.IsError || core.ToolResultHasDisplayMedia(part.ToolResult) || len(part.ToolResult.GuardianReviews) > 0 || part.ToolResult.Name == "update_plan" || part.ToolResult.Name == "ask_user" || planToolCalls[part.ToolResult.ID]) {
				return true
			}
		}
	}
	return false
}

type partSummary struct {
	Type          core.PartType
	Text          string
	PromptExcerpt *string
	ImagePath     string
	ImageData     *struct {
		MediaType string
	}
	FilePath string
	FileData *struct {
		Filename  string
		MediaType string
	}
	DiffComment *diffCommentSummary
}

type diffCommentSummary struct {
	Path        string `json:"path"`
	Instruction string `json:"instruction"`
}

type partsCollector struct {
	displayText      string
	hasDisplayText   bool
	textLines        []string
	rawLegacyText    strings.Builder
	embeddedFiles    map[string]struct{}
	imageCount       int
	fileCount        int
	diffCommentCount int
	firstDiffText    string
	firstDiffPath    string
}

func (c *partsCollector) addTextPart(p partSummary) {
	if p.Text != "" {
		c.rawLegacyText.WriteString(p.Text)
	}
	for _, name := range llm.ExtractEmbeddedFileNames(p.Text) {
		if c.embeddedFiles == nil {
			c.embeddedFiles = make(map[string]struct{})
		}
		if _, seen := c.embeddedFiles[name]; !seen {
			c.embeddedFiles[name] = struct{}{}
			c.fileCount++
		}
	}
	candidate := p.Text
	if p.PromptExcerpt != nil {
		candidate = *p.PromptExcerpt
	}
	if stripped := llm.StripEmbeddedFileText(candidate); stripped != "" {
		c.textLines = append(c.textLines, stripped)
	}
}

func (c *partsCollector) addDiffComment(p partSummary) {
	if p.DiffComment == nil {
		return
	}
	c.diffCommentCount++
	if c.firstDiffText == "" && strings.TrimSpace(p.DiffComment.Instruction) != "" {
		c.firstDiffText = p.DiffComment.Instruction
	}
	if c.firstDiffPath == "" && strings.TrimSpace(p.DiffComment.Path) != "" {
		c.firstDiffPath = p.DiffComment.Path
	}
}

func projectFromParts(parts []partSummary, textContent, clientMessageID string) (string, bool) {
	var c partsCollector
	for _, p := range parts {
		switch p.Type {
		case core.PartGoalSteering, core.PartStallGuardNudge, core.PartJobNotification:
			return "", false
		case core.PartDisplayText:
			c.displayText = p.Text
			c.hasDisplayText = true
		case core.PartText:
			c.addTextPart(p)
		case core.PartImage:
			c.imageCount++
		case core.PartFile:
			c.fileCount++
		case core.PartDiffComment:
			c.addDiffComment(p)
		}
	}
	if isLegacyGoalSteering(c.rawLegacyText.String(), textContent, clientMessageID) {
		return "", false
	}
	visibleText := strings.Join(c.textLines, "\n")
	if c.hasDisplayText && c.displayText != "" {
		visibleText = llm.StripEmbeddedFileText(c.displayText)
	}
	if engine.IsInternalCompactionSummaryText(visibleText) || engine.IsCompactionControlPromptText(visibleText) {
		return "", false
	}
	if snippet := normalizeSnippet(visibleText, SnippetMaxRunes); snippet != "" {
		return snippet, true
	}
	return attachmentFallbackSnippet(c.imageCount, c.fileCount, c.diffCommentCount, c.firstDiffText, c.firstDiffPath)
}

func isLegacyGoalSteering(rawPartsText, textContent, clientMessageID string) bool {
	if strings.TrimSpace(clientMessageID) != "" {
		return false
	}
	raw := rawPartsText
	if strings.TrimSpace(raw) == "" {
		raw = textContent
	}
	return core.IsLegacyGoalSteeringText(raw)
}

func projectFromJSON(partsJSON, textContent, clientMessageID string) (string, bool, error) {
	var parts []partSummary
	if err := json.Unmarshal([]byte(partsJSON), &parts); err != nil {
		return "", false, fmt.Errorf("decode transcript prompt parts: %w", err)
	}
	snippet, visible := projectFromParts(parts, textContent, clientMessageID)
	return snippet, visible, nil
}

// PromptSnippet returns the one-line text a user row shows in prompt
// navigation. ok is false for rows the transcript hides.
func PromptSnippet(parts []core.Part, textContent, clientMessageID string) (snippet string, ok bool) {
	summaries := make([]partSummary, 0, len(parts))
	for _, part := range parts {
		summary := partSummary{Type: part.Type, Text: part.Text, PromptExcerpt: part.PromptExcerpt}
		if comment := part.DiffComment; comment != nil {
			summary.DiffComment = &diffCommentSummary{Path: comment.Path, Instruction: comment.Instruction}
		}
		summaries = append(summaries, summary)
	}
	return projectFromParts(summaries, textContent, clientMessageID)
}

func attachmentFallbackSnippet(images, files, diffComments int, firstDiffText, firstDiffPath string) (string, bool) {
	if diffComments > 0 {
		return diffCommentFallbackSnippet(diffComments, firstDiffText, firstDiffPath), true
	}
	var parts []string
	if images == 1 {
		parts = append(parts, "1 image")
	} else if images > 1 {
		parts = append(parts, fmt.Sprintf("%d images", images))
	}
	if files == 1 {
		parts = append(parts, "1 file")
	} else if files > 1 {
		parts = append(parts, fmt.Sprintf("%d files", files))
	}
	if len(parts) == 0 {
		return "", false
	}
	return "[" + strings.Join(parts, ", ") + " attached]", true
}

func diffCommentFallbackSnippet(diffComments int, firstDiffText, firstDiffPath string) string {
	if snippet := normalizeSnippet(firstDiffText, SnippetMaxRunes); snippet != "" {
		return snippet
	}
	if diffComments == 1 && firstDiffPath != "" {
		return normalizeSnippet("[Diff comment: "+firstDiffPath+"]", SnippetMaxRunes)
	}
	if diffComments == 1 {
		return "[1 diff comment]"
	}
	return fmt.Sprintf("[%d diff comments]", diffComments)
}

func normalizeSnippet(text string, maxRunes int) string {
	fields := strings.Fields(text)
	if len(fields) == 0 || maxRunes <= 0 {
		return ""
	}
	normalized := strings.Join(fields, " ")
	if utf8.RuneCountInString(normalized) <= maxRunes {
		return normalized
	}
	if maxRunes == 1 {
		return "…"
	}
	limit := maxRunes - 1
	count := 0
	for idx := range normalized {
		if count == limit {
			return normalized[:idx] + "…"
		}
		count++
	}
	return normalized
}

type tuple struct {
	seq int
	id  int64
}

func readSessionRev(ctx context.Context, tx *sql.Tx, sessionID string, flags SchemaFlags, errNotFound error) (int64, error) {
	revExpr := "0"
	if flags.HasTranscriptRev {
		revExpr = "transcript_rev"
	}
	var rev int64
	err := tx.QueryRowContext(ctx, "SELECT "+revExpr+" FROM sessions WHERE id = ?", sessionID).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("read transcript revision: %w", err)
	}
	return rev, nil
}

func sqlExpressions(flags SchemaFlags) (tailExpr, clientIDExpr string) {
	tailExpr = "FALSE"
	if flags.HasMessageCompactionTail {
		tailExpr = "COALESCE(compaction_tail, FALSE)"
	}
	clientIDExpr = "''"
	if flags.HasMessageClientID {
		clientIDExpr = "COALESCE(client_message_id, '')"
	}
	return tailExpr, clientIDExpr
}

// SQLite can read octet_length directly from record metadata. Don't load a
// large blob just to decide whether to reject it. Include the denormalized
// text column, which can be as large as the original prompt. The first two
// binds cap user and non-user rows respectively, before reading either.
func payloadColumns(eligible, clientIDExpr string) string {
	const size = `(octet_length(parts) + COALESCE(octet_length(text_content), 0))`
	allowed := `(` + eligible + `) AND ` + size + ` <= CASE WHEN role = 'user' THEN ?1 ELSE ?2 END`
	return `CASE WHEN ` + eligible + ` THEN ` + size + ` ELSE 0 END,
		CASE WHEN ` + allowed + ` THEN parts ELSE '' END,
		CASE WHEN ` + allowed + ` AND role = 'user' THEN COALESCE(text_content, '') ELSE '' END,
		CASE WHEN ` + allowed + ` AND role = 'user' THEN ` + clientIDExpr + ` ELSE '' END`
}

// QuerySQLite reads one revision-coherent, physical-row and byte-bounded page
// of human-visible user prompts from a single read-only SQLite transaction.
func QuerySQLite(ctx context.Context, db *sql.DB, flags SchemaFlags, sessionID string, query Query, errNotFound error) (Page, error) {
	if query.BeforeID > 0 && query.AfterID > 0 {
		return Page{}, fmt.Errorf("before and after cursors cannot be combined")
	}
	limit := NormalizeLimit(query.Limit)

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Page{}, fmt.Errorf("begin transcript prompts read: %w", err)
	}
	defer tx.Rollback()

	rev, err := readSessionRev(ctx, tx, sessionID, flags, errNotFound)
	if err != nil {
		return Page{}, err
	}

	cursor, descending, err := resolveCursor(ctx, tx, sessionID, query)
	if err != nil {
		return Page{}, err
	}

	scanResult, err := scanPromptPage(ctx, tx, flags, sessionID, cursor, descending, limit)
	if err != nil {
		return Page{}, err
	}
	if descending {
		slices.Reverse(scanResult.items)
	}

	page := Page{Rev: rev, Prompts: scanResult.items}
	if descending {
		page.HasMoreBefore = scanResult.hasMore || scanResult.hitCap
		if scanResult.hitCap && scanResult.lastScanned != nil {
			page.NextBefore = scanResult.lastScanned.id
		}
	} else {
		page.HasMoreAfter = scanResult.hasMore || scanResult.hitCap
		if scanResult.hitCap && scanResult.lastScanned != nil {
			page.NextAfter = scanResult.lastScanned.id
		}
	}

	if err := populateTotals(ctx, tx, flags, sessionID, cursor, descending, scanResult, &page); err != nil {
		return Page{}, err
	}
	if err := tx.Commit(); err != nil {
		return Page{}, fmt.Errorf("commit transcript prompts read: %w", err)
	}
	return page, nil
}

func resolveCursor(ctx context.Context, tx *sql.Tx, sessionID string, query Query) (*tuple, bool, error) {
	if query.BeforeID <= 0 && query.AfterID <= 0 {
		return nil, true, nil
	}
	cursorID := query.BeforeID
	descending := true
	if query.AfterID > 0 {
		cursorID = query.AfterID
		descending = false
	}
	var t tuple
	err := tx.QueryRowContext(ctx, "SELECT sequence, id FROM messages WHERE session_id = ? AND id = ?", sessionID, cursorID).Scan(&t.seq, &t.id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrCursorNotFound
	}
	if err != nil {
		return nil, false, fmt.Errorf("lookup prompt cursor: %w", err)
	}
	return &t, descending, nil
}

type pageScanResult struct {
	uninspected bool
	items       []Item
	hasMore     bool
	hitCap      bool
	lastScanned *tuple
}

func effectiveSinglePromptLimit(totalCap int) int {
	if SinglePromptMaxBytes <= 0 {
		return totalCap
	}
	if totalCap > 0 && totalCap < SinglePromptMaxBytes {
		return totalCap
	}
	return SinglePromptMaxBytes
}

// scanPromptPage walks physical rows in (session_id, sequence) order without
// filtering by role in WHERE, guaranteeing SQLite never scans unbounded tool
// or compaction-tail runs to satisfy LIMIT.
func scanPromptPage(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, cursor *tuple, descending bool, limit int) (pageScanResult, error) {
	items := make([]Item, 0, min(limit, 64))
	scanCap := max(PageScanCap, limit+1)
	batchSize := min(max(limit+1, 64), sqlBatchSize)
	singleMax := effectiveSinglePromptLimit(PageMaxDecodedBytes)

	uninspected := false
	scannedRows := 0
	decodedBytes := 0
	var lastTuple *tuple
	if cursor != nil {
		copied := *cursor
		lastTuple = &copied
	}

	for len(items) <= limit && scannedRows < scanCap {
		fetchLimit := min(batchSize, scanCap-scannedRows)
		batchRes, err := scanPromptBatch(ctx, tx, flags, sessionID, lastTuple, descending, fetchLimit, limit-len(items), singleMax, PageMaxDecodedBytes-decodedBytes)
		if err != nil {
			return pageScanResult{}, err
		}
		uninspected = uninspected || batchRes.uninspected
		items = append(items, batchRes.items...)
		scannedRows += batchRes.physicalRows
		decodedBytes += batchRes.decodedBytes
		lastTuple = batchRes.lastScanned
		if batchRes.hasExtra {
			return pageScanResult{uninspected: uninspected, items: items, hasMore: true, lastScanned: lastTuple}, nil
		}
		if batchRes.hitByteCap {
			return pageScanResult{uninspected: uninspected, items: items, hitCap: true, lastScanned: lastTuple}, nil
		}
		if batchRes.physicalRows < fetchLimit {
			return pageScanResult{uninspected: uninspected, items: items, lastScanned: lastTuple}, nil
		}
	}
	return pageScanResult{uninspected: uninspected, items: items, hitCap: scannedRows >= scanCap, lastScanned: lastTuple}, nil
}

type batchScanResult struct {
	uninspected  bool
	items        []Item
	physicalRows int
	decodedBytes int
	lastScanned  *tuple
	hasExtra     bool
	hitByteCap   bool
}

func scanPromptBatch(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	lastTuple *tuple,
	descending bool,
	fetchLimit int,
	remaining int,
	singleMax int,
	remainingBytes int,
) (batchScanResult, error) {
	tailExpr, clientIDExpr := sqlExpressions(flags)
	orderSQL := "ORDER BY sequence ASC, id ASC"
	cmpSQL := " AND (sequence, id) > (?, ?)"
	if descending {
		orderSQL = "ORDER BY sequence DESC, id DESC"
		cmpSQL = " AND (sequence, id) < (?, ?)"
	}
	eligible := "role = 'user' AND NOT " + tailExpr
	args := make([]any, 0, 5)
	args = append(args, singleMax, singleMax, sessionID)
	where := "session_id = ?"
	if lastTuple != nil {
		where += cmpSQL
		args = append(args, lastTuple.seq, lastTuple.id)
	}
	args = append(args, fetchLimit)

	rows, err := tx.QueryContext(ctx, `
		SELECT id, sequence, role, `+tailExpr+`,
		       `+payloadColumns(eligible, clientIDExpr)+`,
		       created_at
		FROM messages
		WHERE `+where+`
		`+orderSQL+`
		LIMIT ?`, args...)
	if err != nil {
		return batchScanResult{}, fmt.Errorf("query transcript prompts page: %w", err)
	}
	defer rows.Close()

	res := batchScanResult{lastScanned: lastTuple}
	for rows.Next() {
		var (
			id              int64
			seq             int
			role            string
			compactionTail  bool
			payloadBytes    int
			partsJSON       string
			textContent     string
			clientMessageID string
			createdAt       time.Time
		)
		if err := rows.Scan(&id, &seq, &role, &compactionTail, &payloadBytes, &partsJSON, &textContent, &clientMessageID, &createdAt); err != nil {
			return res, fmt.Errorf("scan transcript prompt row: %w", err)
		}
		res.physicalRows++
		rowTuple := &tuple{seq: seq, id: id}
		if role != string(core.RoleUser) || compactionTail {
			res.lastScanned = rowTuple
			continue
		}
		if payloadBytes > singleMax {
			// Visibility can't be established without decoding parts. Advance
			// past this row without exposing a synthetic prompt or claiming
			// exact totals. One large upload must not block older pages.
			res.uninspected = true
			res.lastScanned = rowTuple
			continue
		}
		if remainingBytes >= 0 && res.decodedBytes+payloadBytes > remainingBytes {
			res.hitByteCap = true
			return res, nil
		}
		res.decodedBytes += payloadBytes
		snippet, visible, err := projectFromJSON(partsJSON, textContent, clientMessageID)
		if err != nil {
			return res, err
		}
		if !visible {
			res.lastScanned = rowTuple
			continue
		}
		if len(res.items) >= remaining {
			res.hasExtra = true
			return res, nil
		}
		res.lastScanned = rowTuple
		res.items = append(res.items, Item{ID: id, Seq: seq, Snippet: snippet, CreatedAt: createdAt})
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("iterate transcript prompts page: %w", err)
	}
	return res, nil
}

func populateTotals(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, cursor *tuple, descending bool, scan pageScanResult, page *Page) error {
	if scan.uninspected || scan.hitCap {
		return populateCappedPageSides(ctx, tx, flags, sessionID, cursor, descending, page)
	}
	if cursor == nil && !page.HasMoreBefore && !page.HasMoreAfter {
		assignExactTotals(page, 0, 0)
		return nil
	}
	if len(page.Prompts) == 0 {
		return populateEmptyPageTotals(ctx, tx, flags, sessionID, cursor, descending, page)
	}

	rowBudget := CountScanCap
	byteBudget := CountMaxDecodedBytes
	first := tuple{seq: page.Prompts[0].Seq, id: page.Prompts[0].ID}
	last := tuple{seq: page.Prompts[len(page.Prompts)-1].Seq, id: page.Prompts[len(page.Prompts)-1].ID}

	var beforeCount, afterCount int64
	exact := true
	if page.HasMoreBefore || !descending {
		cnt, rowsUsed, bytesUsed, ok, err := countVisiblePrompts(ctx, tx, flags, sessionID, &first, true, false, rowBudget, byteBudget)
		if err != nil {
			return err
		}
		beforeCount = cnt
		rowBudget -= rowsUsed
		byteBudget -= bytesUsed
		exact = exact && ok
		page.HasMoreBefore = !ok || cnt > 0
	}
	if page.HasMoreAfter || (cursor != nil && descending) {
		cnt, ok, hasAny, err := countOppositeAfterSide(ctx, tx, flags, sessionID, &last, rowBudget, byteBudget)
		if err != nil {
			return err
		}
		afterCount = cnt
		exact = exact && ok
		page.HasMoreAfter = hasAny
	}
	if exact {
		assignExactTotals(page, beforeCount, afterCount)
		return nil
	}
	markUncountedPage(page)
	return nil
}

func populateCappedPageSides(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, cursor *tuple, descending bool, page *Page) error {
	if cursor != nil {
		if descending {
			bound := cursor
			inclusive := len(page.Prompts) == 0
			if len(page.Prompts) > 0 {
				last := tuple{seq: page.Prompts[len(page.Prompts)-1].Seq, id: page.Prompts[len(page.Prompts)-1].ID}
				bound = &last
			}
			hasAfter, err := hasVisiblePromptOnSide(ctx, tx, flags, sessionID, bound, false, inclusive)
			if err != nil {
				return err
			}
			page.HasMoreAfter = hasAfter
		} else {
			bound := cursor
			inclusive := len(page.Prompts) == 0
			if len(page.Prompts) > 0 {
				first := tuple{seq: page.Prompts[0].Seq, id: page.Prompts[0].ID}
				bound = &first
			}
			hasBefore, err := hasVisiblePromptOnSide(ctx, tx, flags, sessionID, bound, true, inclusive)
			if err != nil {
				return err
			}
			page.HasMoreBefore = hasBefore
		}
	}
	markUncountedPage(page)
	return nil
}

func hasVisiblePromptOnSide(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, bound *tuple, before, inclusive bool) (bool, error) {
	cnt, _, _, exact, err := countVisiblePrompts(ctx, tx, flags, sessionID, bound, before, inclusive, PageScanCap, PageMaxDecodedBytes)
	if err != nil {
		return false, err
	}
	return cnt > 0 || !exact, nil
}

func countOppositeAfterSide(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, last *tuple, rowBudget, byteBudget int) (count int64, exact, hasAny bool, err error) {
	if rowBudget <= 0 || byteBudget <= 0 {
		found, checkErr := hasVisiblePromptOnSide(ctx, tx, flags, sessionID, last, false, false)
		return 0, false, found, checkErr
	}
	cnt, _, _, ok, err := countVisiblePrompts(ctx, tx, flags, sessionID, last, false, false, rowBudget, byteBudget)
	if err != nil {
		return 0, false, false, err
	}
	return cnt, ok, !ok || cnt > 0, nil
}

func populateEmptyPageTotals(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, cursor *tuple, descending bool, page *Page) error {
	if cursor == nil {
		assignExactTotals(page, 0, 0)
		return nil
	}
	// No visible prompts exist strictly on the scanned side of cursor (and scan
	// cap was not hit). Count the opposite side INCLUSIVELY so a visible cursor
	// row itself is included in the global total (e.g. before=<first> or after=<last>).
	cnt, _, _, ok, err := countVisiblePrompts(ctx, tx, flags, sessionID, cursor, !descending, true, CountScanCap, CountMaxDecodedBytes)
	if err != nil {
		return err
	}
	if ok {
		if descending {
			assignExactTotals(page, 0, cnt)
		} else {
			assignExactTotals(page, cnt, 0)
		}
		return nil
	}
	if descending {
		page.HasMoreAfter = true
	} else {
		page.HasMoreBefore = true
	}
	markUncountedPage(page)
	return nil
}

func markUncountedPage(page *Page) {
	page.TotalExact = false
	page.Total = nil
	page.Omitted = nil
	page.HasMore = page.HasMoreBefore || page.HasMoreAfter
	if page.HasMoreBefore && page.NextBefore == 0 && len(page.Prompts) > 0 {
		page.NextBefore = page.Prompts[0].ID
	}
	if page.HasMoreAfter && page.NextAfter == 0 && len(page.Prompts) > 0 {
		page.NextAfter = page.Prompts[len(page.Prompts)-1].ID
	}
}

func assignExactTotals(page *Page, beforeCount, afterCount int64) {
	total := beforeCount + int64(len(page.Prompts)) + afterCount
	omitted := beforeCount + afterCount
	page.Total = &total
	page.Omitted = &omitted
	page.TotalExact = true
	page.HasMoreBefore = beforeCount > 0
	page.HasMoreAfter = afterCount > 0
	page.HasMore = omitted > 0
	for i := range page.Prompts {
		ord := beforeCount + int64(i) + 1
		page.Prompts[i].Ordinal = &ord
	}
	if page.HasMoreBefore && page.NextBefore == 0 && len(page.Prompts) > 0 {
		page.NextBefore = page.Prompts[0].ID
	}
	if page.HasMoreAfter && page.NextAfter == 0 && len(page.Prompts) > 0 {
		page.NextAfter = page.Prompts[len(page.Prompts)-1].ID
	}
}

// countVisiblePrompts counts visible user prompts on one side of bound using
// physical-row LIMIT and directional row-value index seeks on (session_id, sequence).
// Non-user and compaction-tail rows never copy parts JSON across SQLite.
func countVisiblePrompts(
	ctx context.Context,
	tx *sql.Tx,
	flags SchemaFlags,
	sessionID string,
	bound *tuple,
	before bool,
	inclusive bool,
	rowBudget int,
	byteBudget int,
) (count int64, consumedRows int, consumedBytes int, exact bool, err error) {
	if rowBudget <= 0 || byteBudget <= 0 {
		return 0, 0, 0, false, nil
	}
	tailExpr, clientIDExpr := sqlExpressions(flags)
	eligible := "role = 'user' AND NOT " + tailExpr
	singleMax := effectiveSinglePromptLimit(byteBudget)

	where := "session_id = ?"
	orderSQL := "ORDER BY sequence ASC, id ASC"
	args := []any{singleMax, singleMax, sessionID}
	if before {
		orderSQL = "ORDER BY sequence DESC, id DESC"
	}
	if bound != nil {
		op := ">"
		if before && inclusive {
			op = "<="
		} else if before {
			op = "<"
		} else if inclusive {
			op = ">="
		}
		where += " AND (sequence, id) " + op + " (?, ?)"
		args = append(args, bound.seq, bound.id)
	}
	args = append(args, rowBudget+1)

	rows, err := tx.QueryContext(ctx, `
		SELECT role, `+tailExpr+`,
		       `+payloadColumns(eligible, clientIDExpr)+`
		FROM messages
		WHERE `+where+`
		`+orderSQL+`
		LIMIT ?`, args...)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("count transcript prompts: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			role            string
			compactionTail  bool
			payloadBytes    int
			partsJSON       string
			textContent     string
			clientMessageID string
		)
		if err := rows.Scan(&role, &compactionTail, &payloadBytes, &partsJSON, &textContent, &clientMessageID); err != nil {
			return 0, consumedRows, consumedBytes, false, fmt.Errorf("scan transcript prompt count row: %w", err)
		}
		consumedRows++
		if consumedRows > rowBudget {
			return count, rowBudget, consumedBytes, false, nil
		}
		if role != string(core.RoleUser) || compactionTail {
			continue
		}
		if payloadBytes > singleMax || consumedBytes+payloadBytes > byteBudget {
			return count, consumedRows, consumedBytes, false, nil
		}
		consumedBytes += payloadBytes
		_, visible, err := projectFromJSON(partsJSON, textContent, clientMessageID)
		if err != nil {
			return 0, consumedRows, consumedBytes, false, err
		}
		if visible {
			count++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, consumedRows, consumedBytes, false, fmt.Errorf("iterate transcript prompt count: %w", err)
	}
	return count, consumedRows, consumedBytes, true, nil
}
