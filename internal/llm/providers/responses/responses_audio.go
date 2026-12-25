package responses

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"regexp"
	"slices"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// NeedsMediaCapabilities lets ChatGPT skip discovery on text-only requests.
// Silent tool frames still need ordered results, but not audio decoding.
func NeedsMediaCapabilities(messages []core.Message) bool {
	return hasResponsesMedia(messages, true)
}

// NeedsNonEphemeralMediaCapabilities reports whether messages contain explicit
// user audio uploads or tool media (excluding ephemeral voice handover parts).
func NeedsNonEphemeralMediaCapabilities(messages []core.Message) bool {
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if part.Ephemeral {
				continue
			}
			if isResponsesMediaPart(msg.Role, part, true) {
				return true
			}
		}
	}
	return false
}

func hasResponsesMedia(messages []core.Message, includeFrames bool) bool {
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if isResponsesMediaPart(msg.Role, part, includeFrames) {
				return true
			}
		}
	}
	return false
}

func isResponsesMediaPart(role core.Role, part core.Part, includeFrames bool) bool {
	if role == core.RoleUser {
		return core.IsAudioFilePart(part)
	}
	if role != core.RoleTool || part.Type != core.PartToolResult || part.ToolResult == nil {
		return false
	}
	return slices.ContainsFunc(part.ToolResult.ContentParts, func(item core.ToolContentPart) bool {
		return item.Type == core.ToolContentPartAudioData || (includeFrames && item.Type == core.ToolContentPartImageData)
	})
}

// HasCurrentTurnEphemeralAudio reports whether any user message in the
// unanswered tail (including consecutive batched steering messages) carries an
// ephemeral audio part.
func HasCurrentTurnEphemeralAudio(messages []core.Message) bool {
	return core.HasEphemeralAudio(messages[ephemeralHandoverStart(messages):])
}

func hasEphemeralParts(messages []Message) bool {
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if part.Ephemeral {
				return true
			}
		}
	}
	return false
}

func (r ResponsesRequest) disablesContinuation() bool {
	return r.withoutAudioContinuation || r.omittedVideo || r.ephemeralAudio
}

// prepareResponsesAudio runs before HTTP/SSE or WebSocket setup. Both paths
// share this one materialization and enforce the logical request budget on all
// retained recordings, even when a continuation sends only the newest suffix.
func prepareResponsesAudio(ctx context.Context, req *ResponsesRequest) (bool, error) {
	if err := rejectUntypedResponsesAudio(*req); err != nil {
		return false, err
	}
	if !hasResponsesMedia(req.Messages, false) {
		if hasEphemeralParts(req.Messages) {
			req.Messages = core.StripEphemeralMessages(req.Messages)
			req.Input = nil
		}
		return false, nil
	}
	if !req.AudioInput {
		req.Messages = core.StripEphemeralMessages(req.Messages)
		if !hasResponsesMedia(req.Messages, false) {
			req.Input = nil
			return false, nil
		}
		// Messages must be the source of truth for media validation and notices.
		req.Input = nil
		req.withoutAudioContinuation = true
		return true, nil
	}
	// Messages must be the source of truth for media validation and notices.
	req.Input = nil
	return prepareBudgetedAudio(ctx, req, core.MaxInputAudioBytes)
}

func prepareBudgetedAudio(ctx context.Context, req *ResponsesRequest, limit int64) (bool, error) {
	messages := slices.Clone(req.Messages)
	currentTurn := latestResponsesUserTurnStart(messages)
	ephemeralStart := ephemeralHandoverStart(messages)
	budget := responsesAudioBudget{remaining: limit}
	keptMedia := false
	ephemeralAudio := false
	// Reserve space for the current turn before historical media. Walk the
	// copy backwards without reordering the transcript or its wire items.
	for i := len(messages) - 1; i >= 0; i-- {
		if i < ephemeralStart {
			messages[i] = core.StripEphemeralParts(messages[i])
		}
		prepared, msgMedia, msgEphemeral, err := budget.prepareMessageAudio(ctx, messages[i], i >= currentTurn)
		if err != nil {
			return true, err
		}
		messages[i] = prepared
		keptMedia = keptMedia || msgMedia
		ephemeralAudio = ephemeralAudio || msgEphemeral
	}
	req.Messages = messages
	req.withoutAudioContinuation = budget.omitted
	req.ephemeralAudio = ephemeralAudio
	if ephemeralAudio {
		req.Store = boolPtr(false)
	}
	return keptMedia || budget.omitted, nil
}

func (b *responsesAudioBudget) prepareMessageAudio(ctx context.Context, msg Message, latest bool) (Message, bool, bool, error) {
	copied := false
	dropEphemeral := false
	keptExplicit := false
	keptEphemeral := false
	for j, part := range msg.Parts {
		if !isResponsesMediaPart(msg.Role, part, false) {
			continue
		}
		if part.Ephemeral && msg.Role == core.RoleUser {
			if dropEphemeral {
				continue
			}
			prepared, err := b.prepareEphemeralPart(ctx, part)
			if err != nil {
				if ctx.Err() != nil {
					return msg, false, false, ctx.Err()
				}
				dropEphemeral = true
				continue
			}
			if !copied {
				msg.Parts = slices.Clone(msg.Parts)
				copied = true
			}
			msg.Parts[j] = prepared
			keptEphemeral = true
			continue
		}
		prepared, err := b.preparePart(ctx, part, latest)
		if err != nil {
			return msg, false, false, err
		}
		if !copied {
			msg.Parts = slices.Clone(msg.Parts)
			copied = true
		}
		msg.Parts[j] = prepared
		keptExplicit = true
	}
	if dropEphemeral {
		msg = core.StripEphemeralParts(msg)
		keptEphemeral = false
	}
	return msg, keptExplicit || keptEphemeral, keptEphemeral, nil
}

func (b *responsesAudioBudget) prepareEphemeralPart(ctx context.Context, part Part) (Part, error) {
	file := *part.FileData
	raw, _, err := readResponsesAudioUpload(&file)
	if err != nil {
		return Part{}, err
	}
	file.Base64, file.DurationMS, err = b.prepare(ctx, file.MediaType, raw)
	if err != nil {
		return Part{}, err
	}
	part.FileData = &file
	return part, nil
}

// ephemeralHandoverStart returns the first index after the last assistant or
// tool message so consecutive batched steering messages in the current turn
// keep their ephemeral clips while historical turns are stripped.
func ephemeralHandoverStart(messages []Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == core.RoleAssistant || messages[i].Role == core.RoleTool {
			return i + 1
		}
	}
	return 0
}

// latestResponsesUserTurnStart returns the start index of the latest contiguous
// user message run so batched steering messages share current-turn budget priority.
func latestResponsesUserTurnStart(messages []Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == core.RoleUser {
			for i > 0 && messages[i-1].Role == core.RoleUser {
				i--
			}
			return i
		}
	}
	return 0
}

type responsesAudioBudget struct {
	remaining int64
	omitted   bool
}

func (b *responsesAudioBudget) preparePart(ctx context.Context, part Part, latest bool) (Part, error) {
	if part.Type == PartToolResult {
		return b.prepareToolResult(ctx, part, latest)
	}
	file := *part.FileData
	raw, path, err := readResponsesAudioUpload(&file)
	if err == nil {
		file.Base64, file.DurationMS, err = b.prepare(ctx, file.MediaType, raw)
	}
	if err != nil {
		notice, failure := b.audioFailure(ctx, err, latest)
		if failure == nil && !errors.Is(err, core.ErrAudioByteLimit) {
			// Keep pointing at the saved original (only a verified upload path)
			// so the model can still use tools on it.
			notice = "\n" + core.AudioReferenceNotice(file.Filename, path, err) + "\n"
		}
		return Part{Type: PartText, Text: notice}, failure
	}
	part.FileData = &file
	return part, nil
}

func (b *responsesAudioBudget) prepareToolResult(ctx context.Context, part Part, latest bool) (Part, error) {
	result := *part.ToolResult
	result.ContentParts = slices.Clone(result.ContentParts)
	for i, item := range result.ContentParts {
		if item.Type != core.ToolContentPartAudioData {
			continue
		}
		audio, err := b.prepareToolAudio(ctx, item.AudioData)
		if err != nil {
			notice, failure := b.audioFailure(ctx, err, latest)
			if failure != nil {
				return Part{}, failure
			}
			result.ContentParts[i] = core.ToolContentPart{Type: core.ToolContentPartText, Text: notice}
			continue
		}
		result.ContentParts[i].AudioData = &audio
	}
	part.ToolResult = &result
	return part, nil
}

func (b *responsesAudioBudget) prepareToolAudio(ctx context.Context, original *core.ToolAudioData) (core.ToolAudioData, error) {
	if original == nil {
		return core.ToolAudioData{}, errors.New("missing audio payload")
	}
	audio := *original
	var raw []byte
	var err error
	if audio.BlobID != "" {
		raw, err = uploadstore.ReadAudioBlob(audio.BlobID, core.MaxInputAudioBytes)
	} else {
		raw, err = core.DecodeAudioBase64(audio.Base64, core.MaxInputAudioBytes)
	}
	if err != nil {
		return audio, err
	}
	audio.Base64, audio.DurationMS, err = b.prepare(ctx, audio.MediaType, raw)
	return audio, err
}

// readResponsesAudioUpload returns the recording and, for a verified upload,
// its server-derived path. The transcript's FilePath is never trusted.
func readResponsesAudioUpload(file *core.ToolFileData) ([]byte, string, error) {
	if file.UploadID == "" {
		if file.Base64 == "" {
			return nil, "", errors.New("missing approved upload reference")
		}
		// Legacy structured parts may have stored inline audio before original
		// references were used. A local path is never an alternative source.
		raw, err := core.DecodeAudioBase64(file.Base64, uploadstore.MaxAttachmentBytes)
		return raw, "", err
	}
	ref, path, raw, err := uploadstore.ResolveReference(file.UploadID)
	if err != nil {
		return nil, "", err
	}
	if core.AudioMediaType(file.MediaType) != uploadstore.NormalizeAudioMediaType(ref.Filename, ref.MediaType, raw) {
		return nil, "", errors.New("approved upload does not match the recorded audio type")
	}
	return raw, path, nil
}

func (b *responsesAudioBudget) prepare(ctx context.Context, mediaType string, raw []byte) (string, int64, error) {
	wav, duration, err := core.PrepareAudio(ctx, mediaType, raw, b.remaining)
	if err != nil {
		return "", 0, err
	}
	b.remaining -= int64(len(wav))
	return base64.StdEncoding.EncodeToString(wav), duration, nil
}

// audioFailure fails the request only for cancellation or an over-budget
// current turn. Recordings that cannot be decoded (missing ffmpeg, malformed or
// too long) degrade to a notice so the turn still goes through.
func (b *responsesAudioBudget) audioFailure(ctx context.Context, err error, latest bool) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if latest && errors.Is(err, core.ErrAudioByteLimit) {
		return "", errors.New("audio exceeds the 64 MiB decoded limit for this turn; send fewer or shorter recordings")
	}
	b.omitted = true
	return "\n" + core.AudioUnavailableNotice + "\n", nil
}

// Native audio must go through the structured transcript so caller-supplied
// wire items cannot bypass the decoder or the aggregate continuation budget.
func rejectUntypedResponsesAudio(req ResponsesRequest) error {
	for _, item := range req.Input {
		if bytes.Contains(item.Raw, []byte(`"audio_url"`)) || hasUntypedResponsesAudio(item.Content) || slices.ContainsFunc(item.OutputParts, func(p ResponsesToolOutputPart) bool {
			return p.Type == "input_audio" || p.AudioURL != ""
		}) {
			return errors.New("Responses audio requires structured message parts, not prebuilt wire input")
		}
	}
	for _, msg := range req.Messages {
		for _, part := range msg.Parts {
			if part.ProviderReplay != nil && bytes.Contains(part.ProviderReplay.Raw, []byte(`"audio_url"`)) {
				return errors.New("Responses audio cannot be sent as opaque provider replay")
			}
		}
	}
	return nil
}

func hasUntypedResponsesAudio(content any) bool {
	const audioType = "input_audio"
	switch parts := content.(type) {
	case []ResponsesContentPart:
		return slices.ContainsFunc(parts, func(p ResponsesContentPart) bool { return p.Type == audioType || p.AudioURL != "" })
	case []any: // Content decoded into interface{} from JSON.
		for _, entry := range parts {
			if part, ok := entry.(map[string]any); ok && (part["type"] == audioType || part["audio_url"] != nil) {
				return true
			}
		}
	}
	return false
}

// Error responses can quote part of an invalid data URL. Keep the provider's
// error shape and message while removing any echoed recording bytes.
var responsesAudioDataURL = regexp.MustCompile(`(?i)data:audio/[a-z0-9.+-]+;base64,[a-z0-9+/_=-]+`)
var responsesFrameDataURL = regexp.MustCompile(`(?i)data:image/jpeg;base64,[a-z0-9+/_=-]+`)

func redactResponsesAudioBytes(body []byte) []byte {
	if !bytes.Contains(body, []byte(";base64,")) {
		return body
	}
	body = responsesAudioDataURL.ReplaceAll(body, []byte("[audio data omitted]"))
	return responsesFrameDataURL.ReplaceAll(body, []byte("[frame data omitted]"))
}

// Surface omission to the user as well as including a notice in the prompt.
func addResponsesAudioNotice(stream *Stream, req ResponsesRequest) {
	if !req.withoutAudioContinuation || *stream == nil {
		return
	}
	notice := core.AudioUnsupportedNotice
	if req.AudioInput {
		notice = core.AudioUnavailableNotice
	}
	*stream = &responsesAudioNoticeStream{Stream: *stream, notice: core.WarningPhasePrefix + notice}
}

type responsesAudioNoticeStream struct {
	Stream
	notice string
}

func (s *responsesAudioNoticeStream) Recv() (Event, error) {
	if s.notice != "" {
		notice := s.notice
		s.notice = ""
		return Event{Type: core.EventPhase, Text: notice}, nil
	}
	return s.Stream.Recv()
}
