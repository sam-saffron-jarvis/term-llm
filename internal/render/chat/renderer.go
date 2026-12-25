package chat

import (
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/subagentview"
	"github.com/term-llm/term-llm/internal/ui"
)

// historyBuilderPool reuses strings.Builder instances across renderHistory
// calls to reduce per-frame allocations in the hot render path.
var historyBuilderPool = sync.Pool{
	New: func() any { return new(strings.Builder) },
}

const (
	fnv64Offset = 14695981039346656037
	fnv64Prime  = 1099511628211
)

// RenderMode determines how content is displayed
type RenderMode int

const (
	RenderModeInline    RenderMode = iota // Traditional inline mode with scrollback
	RenderModeAltScreen                   // Full-screen alternate screen mode
)

// ViewportState tracks the viewport scroll position
type ViewportState struct {
	Height       int // Visible height in lines
	ScrollOffset int // Scroll offset from bottom (0 = bottom)
	AtBottom     bool
}

// RenderState holds all state needed for rendering
type RenderState struct {
	Messages                    []session.Message
	HistorySignature            uint64 // Optional cached signature of Messages; zero computes it here.
	Viewport                    ViewportState
	Mode                        RenderMode
	Width                       int
	Height                      int
	ReasoningExpansionOverrides map[int]bool
	ScriptExpansionOverrides    map[string]bool
	PersistedSubagents          map[string]subagentview.CompletedRun
}

// MarkdownRenderer is a function that renders markdown content
type MarkdownRenderer func(content string, width int) string

// sigCacheEntry caches the expensive messagePartsSignature result for a message.
// Validity is checked via cheap comparisons before reuse.
type sigCacheEntry struct {
	textLen       int
	partsCnt      int
	textHash      uint64 // FNV-1a of TextContent for same-length change detection
	sig           uint64
	scriptArgs    map[int]scriptArgsSignatureEntry
	scriptResults map[int]scriptResultSignatureEntry
}

// UserMessageAnchor locates a rendered user prompt in history content.
type UserMessageAnchor struct {
	MessageID          int64
	StartLine          int
	InteractiveEndLine int
	EndLine            int
	Preview            string
}

// Renderer provides virtualized chat rendering with caching.
type Renderer struct {
	// Dimensions
	width  int
	height int

	// Caches
	blockCache *BlockCache
	sigCache   map[int64]sigCacheEntry // message ID → cached parts signature
	scripts    historyScriptLabels

	lastReasoningLineOrdinals map[int]int
	lastScriptLineHits        map[int]ui.ScriptHeaderHit
	lastUserMessageAnchors    []UserMessageAnchor

	// Configuration
	markdownRenderer MarkdownRenderer
	toolsExpanded    bool
	imageRenderer    ui.ImageArtifactRenderer
	reasoningConfig  config.ReasoningConfig
}

// NewRenderer creates a new chat renderer with the given dimensions.
func NewRenderer(width, height int) *Renderer {
	// Size cache proportional to viewport: estimate ~5 lines/message average,
	// then 3x buffer for smooth scrolling. Minimum 50, maximum 2000.
	cacheSize := (height / 5) * 3
	if cacheSize < 50 {
		cacheSize = 50
	} else if cacheSize > maxBlockCacheSize {
		cacheSize = maxBlockCacheSize
	}
	r := &Renderer{
		width:           width,
		height:          height,
		blockCache:      NewBlockCache(cacheSize),
		sigCache:        make(map[int64]sigCacheEntry),
		reasoningConfig: config.DefaultReasoningConfig(),
	}
	return r
}

// SetSize updates the terminal dimensions and invalidates width-dependent caches.
func (r *Renderer) SetSize(width, height int) {
	widthChanged := r.width != width
	r.width = width
	r.height = height

	if widthChanged {
		// Width affects all rendered content - invalidate everything
		r.blockCache.InvalidateAll()
	}
}

// SetMarkdownRenderer sets the function used to render markdown.
func (r *Renderer) SetMarkdownRenderer(renderer MarkdownRenderer) {
	r.markdownRenderer = renderer
}

// SetToolsExpanded toggles expanded tool rendering.
func (r *Renderer) SetToolsExpanded(v bool) {
	r.toolsExpanded = v
	r.blockCache.InvalidateAll()
}

// SetImageRenderer configures how generated-image artifacts are rendered.
func (r *Renderer) SetImageRenderer(renderer ui.ImageArtifactRenderer) {
	r.imageRenderer = renderer
	r.blockCache.InvalidateAll()
}

// SetReasoningConfig configures historical reasoning summary/raw rendering.
func (r *Renderer) SetReasoningConfig(cfg config.ReasoningConfig) {
	if r.reasoningConfig == cfg {
		return
	}
	r.reasoningConfig = cfg
	r.blockCache.InvalidateAll()
	clear(r.sigCache)
}

// InvalidateCache forces re-rendering of all cached content.
func (r *Renderer) InvalidateCache() {
	r.blockCache.InvalidateAll()
	clear(r.sigCache)
}

// Render returns the full view content for the current state.
func (r *Renderer) Render(state RenderState) string {
	// Inline mode has already flushed history to scrollback, so it renders
	// history only when scrolled up.
	if state.Mode == RenderModeAltScreen || state.Viewport.ScrollOffset > 0 {
		return r.renderHistory(state)
	}
	return ""
}

// renderHistory renders the message history with virtualization.
func (r *Renderer) renderHistory(state RenderState) string {
	r.lastReasoningLineOrdinals = make(map[int]int)
	r.lastScriptLineHits = make(map[int]ui.ScriptHeaderHit)
	r.lastUserMessageAnchors = nil
	sig := state.HistorySignature
	if sig == 0 {
		sig = r.CachedHistorySignature(state.Messages)
	}
	r.prepareScriptLabels(state.Messages, sig)
	if len(state.Messages) == 0 {
		return ""
	}

	start := 0
	end := len(state.Messages)
	if state.Mode != RenderModeAltScreen {
		// Inline mode keeps message-window virtualization while using scroll offset.
		vp := NewVirtualViewport(r.width, state.Viewport.Height)
		start, end = vp.GetVisibleRange(state.Messages, state.Viewport.ScrollOffset)
	}

	// Alt-screen renders the full history into Bubble Tea's viewport. A viewport-sized
	// cache thrashes in that mode because one render pass evicts blocks needed by
	// the next pass. Grow the cache to cover the current rendered range (bounded by
	// maxBlockCacheSize) so warm frames reuse rendered markdown instead of
	// re-rendering every message on each View().
	r.blockCache.EnsureCapacity(end - start)

	// Render visible conversation roles plus compact path-note activity. Other
	// developer/system/tool messages remain inspector-only.
	b := historyBuilderPool.Get().(*strings.Builder)
	b.Reset()
	defer historyBuilderPool.Put(b)
	reasoningOrdinal := 0
	lineCursor := 0
	trailingNewlines := 0
	var previousLastType ui.SegmentType
	hasPreviousRenderedSegment := false
	for i := start; i < end; i++ {
		msg := &state.Messages[i]
		if msg.CompactionTail {
			continue
		}
		// Skip non-renderable roles. Path notes are developer context, but their
		// compact non-authoritative placeholder is intentionally visible.
		pathNote := false
		if msg.Role == core.RoleDeveloper {
			_, pathNote = msg.PathNoteProvenance()
		}
		if msg.Role != core.RoleUser && msg.Role != core.RoleAssistant && msg.Role != core.RoleEvent && !pathNote {
			continue
		}
		block := r.getOrRenderBlock(msg, i, state.Messages, reasoningOrdinal, state.ReasoningExpansionOverrides, state.ScriptExpansionOverrides, state.PersistedSubagents)
		if block.Rendered != "" {
			if hasPreviousRenderedSegment && block.HasSegmentTypes {
				padding := ui.NewlinePadding(trailingNewlines, ui.SegmentBoundaryTrailingNewlines(previousLastType, block.FirstSegmentType))
				b.WriteString(padding)
				lineCursor += len(padding)
				trailingNewlines += len(padding)
			}
			blockStartLine := lineCursor
			if block.UserPreview != "" {
				interactive := strings.TrimRight(block.Rendered, "\n")
				interactiveLines := 0
				if interactive != "" {
					interactiveLines = strings.Count(interactive, "\n") + 1
				}
				r.lastUserMessageAnchors = append(r.lastUserMessageAnchors, UserMessageAnchor{
					MessageID:          block.MessageID,
					StartLine:          blockStartLine,
					InteractiveEndLine: blockStartLine + interactiveLines,
					EndLine:            blockStartLine + strings.Count(block.Rendered, "\n"),
					Preview:            block.UserPreview,
				})
			}
			for offsetIdx, offset := range block.ReasoningLineOffsets {
				r.lastReasoningLineOrdinals[blockStartLine+offset] = reasoningOrdinal + offsetIdx
			}
			r.recordScriptBlockHeaders(block, blockStartLine)
			b.WriteString(block.Rendered)
			lineCursor += strings.Count(block.Rendered, "\n")
			trailingNewlines = ui.CountTrailingNewlines(block.Rendered)
			if block.HasSegmentTypes {
				previousLastType = block.LastSegmentType
				hasPreviousRenderedSegment = true
			}
		}
		reasoningOrdinal += block.ReasoningCount
	}

	// Clone so the returned string doesn't share the builder's backing
	// array, which will be overwritten when the pool reuses this builder.
	return strings.Clone(b.String())
}

// ReasoningLineOrdinalsSnapshot returns a copy of the history line-to-reasoning
// ordinal map from the most recent Render call.
func (r *Renderer) ReasoningLineOrdinalsSnapshot() map[int]int {
	if r == nil || len(r.lastReasoningLineOrdinals) == 0 {
		return nil
	}
	out := make(map[int]int, len(r.lastReasoningLineOrdinals))
	for line, ordinal := range r.lastReasoningLineOrdinals {
		out[line] = ordinal
	}
	return out
}

// UserMessageAnchorsSnapshot returns a copy of user prompt locations from the
// most recent history render.
func (r *Renderer) UserMessageAnchorsSnapshot() []UserMessageAnchor {
	if r == nil || len(r.lastUserMessageAnchors) == 0 {
		return nil
	}
	return append([]UserMessageAnchor(nil), r.lastUserMessageAnchors...)
}

// MessageHistorySignature fingerprints rendered message history so cache validity
// does not rely on message count alone.
func MessageHistorySignature(messages []session.Message) uint64 {
	h := uint64(fnv64Offset)
	for i := range messages {
		msg := &messages[i]
		h = writeInt64Hash(h, msg.ID)
		h = writeIntHash(h, msg.Sequence)
		h = writeStringHash(h, string(msg.Role))
		h = writeStringHash(h, msg.TextContent)
		h = writeBoolHash(h, msg.CompactionTail)
		h = writeUint64Hash(h, messagePartsSignature(msg))
	}
	return h
}

// CachedHistorySignature fingerprints message history like MessageHistorySignature
// but memoizes per-message content hashes via the renderer's sigCache, so unchanged
// messages cost O(1) instead of O(content bytes). Like the block cache, it relies on
// quickTextHash validators to detect same-ID content changes, so its values are not
// comparable with MessageHistorySignature output.
func (r *Renderer) CachedHistorySignature(messages []session.Message) uint64 {
	if r == nil {
		return MessageHistorySignature(messages)
	}
	h := uint64(fnv64Offset)
	scripts := make(scriptSignatureBatch)
	for i := range messages {
		msg := &messages[i]
		h = writeInt64Hash(h, msg.ID)
		h = writeIntHash(h, msg.Sequence)
		h = writeStringHash(h, string(msg.Role))
		h = writeBoolHash(h, msg.CompactionTail)
		h = writeUint64Hash(h, r.cachedPartsSignature(msg))
		h = scripts.signature(r, h, msg)
	}
	return h
}

// getOrRenderBlock gets a rendered block from cache or renders it.
func (r *Renderer) getOrRenderBlock(msg *session.Message, index int, messages []session.Message, reasoningOrdinalBase int, reasoningOverrides map[int]bool, scriptOverrides map[string]bool, persistedSubagents map[string]subagentview.CompletedRun) *MessageBlock {
	projectionSignature := persistedSubagentSignature(msg, persistedSubagents)
	cacheKey := r.blockCacheKey(msg, index, projectionSignature)
	cacheKey.scriptExpansionSignature = scriptExpansionSignature(msg, scriptOverrides, r.toolsExpanded)
	cacheKey.scriptPresentationSignature = r.scripts.blocks[index].fingerprint
	block := r.blockCache.Get(cacheKey)
	if block == nil {
		block = r.renderMessageBlockWithOverrides(msg, index, messages, 0, nil, scriptOverrides, persistedSubagents)
		r.blockCache.Put(cacheKey, block)
	}
	if !reasoningOverridesAffectBlock(reasoningOrdinalBase, block.ReasoningCount, reasoningOverrides) {
		return block
	}
	return r.renderMessageBlockWithOverrides(msg, index, messages, reasoningOrdinalBase, reasoningOverrides, scriptOverrides, persistedSubagents)
}

func reasoningOverridesAffectBlock(baseOrdinal, reasoningCount int, overrides map[int]bool) bool {
	if reasoningCount <= 0 || len(overrides) == 0 {
		return false
	}
	end := baseOrdinal + reasoningCount
	for ordinal := range overrides {
		if ordinal >= baseOrdinal && ordinal < end {
			return true
		}
	}
	return false
}

func persistedSubagentSignature(msg *session.Message, runs map[string]subagentview.CompletedRun) uint64 {
	if msg == nil || len(runs) == 0 {
		return 0
	}
	h := uint64(fnv64Offset)
	matched := false
	for _, part := range msg.Parts {
		if part.Type != core.PartToolCall || part.ToolCall == nil {
			continue
		}
		if run, ok := runs[part.ToolCall.ID]; ok {
			h = writeUint64Hash(h, run.Fingerprint)
			matched = true
		}
	}
	if !matched {
		return 0
	}
	return h
}

// blockCacheKey generates a cache key for a message.
// Key includes a content fingerprint, not just message ID, so stale blocks
// cannot survive same-ID content changes.
func (r *Renderer) blockCacheKey(msg *session.Message, index int, projectionSignature ...uint64) blockCacheKey {
	var persistedSignature uint64
	if len(projectionSignature) > 0 {
		persistedSignature = projectionSignature[0]
	}
	return blockCacheKey{
		messageID:                  msg.ID,
		width:                      r.width,
		toolsExpanded:              r.toolsExpanded,
		partsSignature:             r.cachedPartsSignature(msg),
		persistedSubagentSignature: persistedSignature,
	}
}

// cachedPartsSignature returns the parts signature for a message, using a
// per-message cache to avoid recomputing the expensive hash on every frame.
// Cache validity is checked via cheap length comparisons and a text hash.
func (r *Renderer) cachedPartsSignature(msg *session.Message) uint64 {
	th := quickTextHash(msg.TextContent)
	if entry, ok := r.sigCache[msg.ID]; ok {
		if entry.textLen == len(msg.TextContent) && entry.partsCnt == len(msg.Parts) && entry.textHash == th {
			return entry.sig
		}
	}
	sig := messagePartsSignature(msg)
	r.sigCache[msg.ID] = sigCacheEntry{
		textLen:  len(msg.TextContent),
		partsCnt: len(msg.Parts),
		textHash: th,
		sig:      sig,
	}
	return sig
}

// quickTextHash computes a fast hash of a string for cache invalidation.
// Only samples the first and last 64 bytes plus the length to avoid O(n)
// hashing on every frame for large messages. Uses inline FNV-1a to avoid
// heap allocations from fnv.New64a() and []byte conversions.
func quickTextHash[S ~string | ~[]byte](s S) uint64 {
	h := uint64(fnv64Offset)
	n := len(s)
	if n <= 128 {
		for i := 0; i < n; i++ {
			h ^= uint64(s[i])
			h *= fnv64Prime
		}
	} else {
		for i := 0; i < 64; i++ {
			h ^= uint64(s[i])
			h *= fnv64Prime
		}
		for i := n - 64; i < n; i++ {
			h ^= uint64(s[i])
			h *= fnv64Prime
		}
	}
	h ^= uint64(n)
	h *= fnv64Prime
	return h
}

func messagePartsSignature(msg *session.Message) uint64 {
	h := uint64(fnv64Offset)
	h = writeStringHash(h, msg.TextContent)
	h = writeIntHash(h, len(msg.Parts))
	for i := range msg.Parts {
		part := &msg.Parts[i]
		h = writeStringHash(h, string(part.Type))
		h = writeStringHash(h, part.Text)
		h = writeStringHash(h, part.ReasoningContent)
		for _, summaryPart := range part.ReasoningSummaryParts {
			h = writeStringHash(h, summaryPart)
		}
		h = writeStringHash(h, string(part.ReasoningKind))
		h = writeStringHash(h, part.ReasoningSummaryTitle)
		h = writeStringHash(h, part.ReasoningItemID)
		h = writeStringHash(h, part.ReasoningEncryptedContent)
		h = writeStringHash(h, part.ImagePath)
		if part.ImageData != nil {
			h = writeStringHash(h, part.ImageData.MediaType)
			h = writeStringHash(h, part.ImageData.Base64)
		}
		if part.ToolCall != nil {
			h = writeStringHash(h, part.ToolCall.ID)
			h = writeStringHash(h, part.ToolCall.Name)
			h = writeBytesHash(h, part.ToolCall.Arguments)
		}
		if part.ToolResult != nil {
			h = writeStringHash(h, part.ToolResult.ID)
			h = writeStringHash(h, part.ToolResult.Name)
			h = writeStringHash(h, part.ToolResult.Content)
			h = writeStringHash(h, part.ToolResult.Display)
			h = writeBoolHash(h, part.ToolResult.IsError)
			for _, diff := range part.ToolResult.Diffs {
				h = writeStringHash(h, diff.File)
				h = writeStringHash(h, diff.Old)
				h = writeStringHash(h, diff.New)
				h = writeIntHash(h, diff.Line)
				h = writeStringHash(h, diff.Operation)
			}
			for _, image := range part.ToolResult.Images {
				h = writeStringHash(h, image)
			}
			for _, media := range part.ToolResult.Media {
				h = writeStringHash(h, media.Reference)
				h = writeStringHash(h, media.SourcePath)
				h = writeStringHash(h, media.StoredPath)
				h = writeStringHash(h, media.MediaType)
				h = writeStringHash(h, media.Name)
				h = writeStringHash(h, media.Caption)
			}
			for _, contentPart := range part.ToolResult.ContentParts {
				h = writeStringHash(h, string(contentPart.Type))
				h = writeStringHash(h, contentPart.Text)
				if contentPart.ImageData != nil {
					h = writeStringHash(h, contentPart.ImageData.MediaType)
					h = writeStringHash(h, contentPart.ImageData.Base64)
				}
			}
		}
	}
	return h
}

// write*Hash helpers inline FNV-1a over primitive fields on the render
// cache path. They avoid hash.Hash64 interface dispatch and []byte(s)
// conversions, and length-prefix variable-width fields to avoid delimiter
// ambiguities without allocating.
func writeStringHash(h uint64, s string) uint64 {
	h = writeUint64Hash(h, uint64(len(s)))
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnv64Prime
	}
	return h
}

func writeBytesHash(h uint64, b []byte) uint64 {
	h = writeUint64Hash(h, uint64(len(b)))
	for i := 0; i < len(b); i++ {
		h ^= uint64(b[i])
		h *= fnv64Prime
	}
	return h
}

func writeBoolHash(h uint64, v bool) uint64 {
	if v {
		return writeUint64Hash(h, 1)
	}
	return writeUint64Hash(h, 0)
}

func writeIntHash(h uint64, v int) uint64 {
	return writeUint64Hash(h, uint64(v))
}

func writeInt64Hash(h uint64, v int64) uint64 {
	return writeUint64Hash(h, uint64(v))
}

func writeUint64Hash(h uint64, v uint64) uint64 {
	for i := 0; i < 8; i++ {
		h ^= uint64(byte(v))
		h *= fnv64Prime
		v >>= 8
	}
	return h
}

func (r *Renderer) renderMessageBlockWithOverrides(msg *session.Message, index int, messages []session.Message, reasoningOrdinalBase int, reasoningOverrides map[int]bool, scriptOverrides map[string]bool, persistedSubagents map[string]subagentview.CompletedRun) *MessageBlock {
	rb := NewMessageBlockRendererWithContext(r.width, r.markdownRenderer, messages, index, r.toolsExpanded)
	rb.SetImageRenderer(r.imageRenderer)
	rb.SetReasoningConfig(r.reasoningConfig)
	rb.SetReasoningExpansionOverrides(reasoningOrdinalBase, reasoningOverrides)
	rb.SetScriptExpansionOverrides(scriptOverrides)
	rb.scripts = &r.scripts
	rb.SetPersistedSubagents(persistedSubagents)
	return rb.Render(msg)
}
