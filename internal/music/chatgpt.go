package music

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/buildinfo"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/oauth"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/soundproto"
)

const (
	chatGPTBackendBaseURL           = "https://chatgpt.com/backend-api"
	chatGPTSoundDefaultDuration     = 10.0
	chatGPTSoundDefaultPollInterval = 4 * time.Second
	chatGPTSoundMaxMCPBytes         = 4 << 20
	chatGPTSoundMaxWAVBytes         = 116_000_000
	chatGPTSoundMaxContBytes        = 10 << 20
	chatGPTLoginHint                = "ChatGPT Sound requires ChatGPT login — run 'term-llm auth login chatgpt'"
)

var (
	// ChatGPTFormats lists the audio formats returned by ChatGPT Sound.
	ChatGPTFormats = []string{"wav"}

	soundTaskIDPattern = regexp.MustCompile(`(?i)\b(?:ag|audiogen)_[a-f0-9]{16,64}\b`)

	// Test seams mirroring internal/llm/providers/responsesproviders/chatgpt_transcribe.go.
	loadChatGPTMusicCreds            = credentials.GetChatGPTCredentials
	refreshChatGPTMusicCreds         = credentials.RefreshChatGPTCredentials
	refreshRejectedChatGPTMusicCreds = credentials.RefreshRejectedChatGPTCredentials
	clearChatGPTMusicCreds           = credentials.ClearCredentialsAfterRefresh
)

// ChatGPTProvider generates audio clips through ChatGPT Sound (/backend-api/ps/mcp).
type ChatGPTProvider struct {
	baseURL             string
	creds               *credentials.ChatGPTCredentials
	delegated           bool
	client              *http.Client
	downloadClient      *http.Client
	validateSignedURLFn func(*url.URL) error
}

func newChatGPTProvider(baseURL string, creds *credentials.ChatGPTCredentials, delegated bool, client *http.Client) *ChatGPTProvider {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute, CheckRedirect: refuseRedirects}
	}
	return &ChatGPTProvider{
		baseURL:             strings.TrimRight(baseURL, "/"),
		creds:               creds,
		delegated:           delegated,
		client:              client,
		downloadClient:      &http.Client{Timeout: 2 * time.Minute, CheckRedirect: refuseRedirects},
		validateSignedURLFn: validateSoundSignedURL,
	}
}

func refuseRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func chatGPTMusicRefreshError(creds *credentials.ChatGPTCredentials, err error) error {
	if !errors.Is(err, oauth.ErrChatGPTRefreshTokenInvalid) {
		return fmt.Errorf("refresh ChatGPT session: %w", err)
	}
	if clearErr := clearChatGPTMusicCreds(err, creds.RefreshToken); clearErr != nil {
		return fmt.Errorf("ChatGPT session expired and clearing stored credentials failed: %w", clearErr)
	}
	return fmt.Errorf("ChatGPT session expired; %s again: %w", chatGPTLoginHint, err)
}

// Generate creates a new clip or extends a paired private .dat continuation via ChatGPT Sound.
func (p *ChatGPTProvider) Generate(ctx context.Context, req Request) (*Result, error) {
	plan, err := p.prepareRequest(req)
	if err != nil {
		return nil, err
	}
	debug := req.Debug || req.DebugRaw
	args := map[string]any{
		"caption": soundproto.Caption{Description: plan.prompt},
		"seconds": plan.seconds,
	}
	if len(plan.sections) > 0 {
		args["sections"] = plan.sections
	}
	if plan.seed != nil {
		args["seed"] = *plan.seed
	}
	toolName := "sound.generate_audio"
	if plan.extendPath != "" {
		uploaded, err := p.uploadContinuationFile(ctx, plan.extendPath, debug)
		if err != nil {
			return nil, err
		}
		toolName = "sound.extend_audio"
		args["source_state"] = map[string]string{
			"download_url": uploaded.DownloadURL,
			"file_id":      uploaded.FileID,
		}
	}

	// Never replay generate_audio/extend_audio on uncertain transport or server errors.
	rpcID := 1
	outcome, err := p.callMCP(ctx, rpcID, toolName, args, debug)
	if err != nil {
		return nil, unwrapRetryableError(err)
	}
	if outcome.wav != nil {
		return p.materializeResult(ctx, outcome, req.IncludeContinuation, debug)
	}
	if outcome.terminalErr != nil {
		return nil, outcome.terminalErr
	}
	if outcome.taskID == "" {
		return nil, fmt.Errorf("ChatGPT Sound did not return downloadable audio or a pending task")
	}

	return p.pollUntilDone(ctx, outcome.taskID, outcome.unknownStatus, rpcID, req, debug)
}

func (p *ChatGPTProvider) pollUntilDone(ctx context.Context, taskID string, initialUnknown bool, rpcID int, req Request, debug bool) (*Result, error) {
	interval := req.PollInterval
	if interval <= 0 {
		interval = chatGPTSoundDefaultPollInterval
	}
	timeout := req.PollTimeout
	if timeout <= 0 {
		timeout = defaultPollTimeout
	}
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	consecutiveUnknowns := 0
	if initialUnknown {
		consecutiveUnknowns = 1
	}
	nextWait := interval
	for {
		if err := waitContext(pollCtx, nextWait); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, context.Canceled
			}
			return nil, fmt.Errorf("timed out waiting for ChatGPT Sound generation: %w", err)
		}
		nextWait = interval
		rpcID++
		outcome, err := p.callMCP(pollCtx, rpcID, "sound.get_audio_result", map[string]any{"task_id": taskID}, debug)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, context.Canceled
			}
			var retryErr *soundRetryableError
			if errors.As(err, &retryErr) && pollCtx.Err() == nil {
				if retryErr.retryAfter > nextWait {
					nextWait = retryErr.retryAfter
				}
				continue
			}
			if errors.Is(pollCtx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("timed out waiting for ChatGPT Sound generation: %w", pollCtx.Err())
			}
			return nil, unwrapRetryableError(err)
		}
		if outcome.wav != nil {
			// Use the original ctx for asset download rather than the poll deadline.
			return p.materializeResult(ctx, outcome, req.IncludeContinuation, debug)
		}
		if outcome.terminalErr != nil {
			return nil, outcome.terminalErr
		}
		if outcome.unknownStatus {
			consecutiveUnknowns++
			if consecutiveUnknowns >= 2 {
				return nil, fmt.Errorf("ChatGPT Sound could not confirm completion for the submitted task")
			}
			continue
		}
		consecutiveUnknowns = 0
	}
}

func waitContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type chatGPTSoundPlan struct {
	prompt     string
	seconds    float64
	sections   []soundproto.Section
	seed       *int64
	extendPath string
}

func (p *ChatGPTProvider) prepareRequest(req Request) (*chatGPTSoundPlan, error) {
	if err := rejectUnsupportedChatGPTOptions(req); err != nil {
		return nil, err
	}
	prompt, err := soundproto.ValidateCaption(req.Prompt)
	if err != nil {
		if strings.TrimSpace(req.Prompt) == "" {
			return nil, fmt.Errorf("prompt is required")
		}
		return nil, err
	}
	if strings.TrimSpace(req.Model) != "" {
		return nil, fmt.Errorf("ChatGPT Sound uses a fixed Sound connector and does not accept --model")
	}
	if format := strings.TrimSpace(req.Format); format != "" && format != "wav" {
		return nil, fmt.Errorf("ChatGPT Sound only outputs wav format (got %q)", format)
	}
	sec, err := resolveChatGPTDuration(req)
	if err != nil {
		return nil, err
	}
	seed, err := parseChatGPTSeed(req.Seed)
	if err != nil {
		return nil, err
	}
	sections, err := parseChatGPTSections(req.Sections, sec)
	if err != nil {
		return nil, err
	}
	extendPath := strings.TrimSpace(req.ExtendPath)
	if extendPath != "" {
		if p.delegated {
			return nil, fmt.Errorf("--extend requires direct ChatGPT login; the managed credential proxy does not forward file uploads or sound.extend_audio")
		}
		if err := validateExtendFilePath(extendPath); err != nil {
			return nil, err
		}
	}
	return &chatGPTSoundPlan{prompt: prompt, seconds: sec, sections: sections, seed: seed, extendPath: extendPath}, nil
}

func rejectUnsupportedChatGPTOptions(req Request) error {
	switch {
	case req.QuoteOnly:
		return fmt.Errorf("--quote is only supported by Venice")
	case req.Streaming:
		return fmt.Errorf("ChatGPT Sound does not support --streaming")
	case req.Detailed || req.WithTimestamps || len(req.CompositionPlan) != 0 || req.RespectSectionsDurationsSet || req.StoreForInpainting || req.SignWithC2PA:
		return fmt.Errorf("ChatGPT Sound does not support ElevenLabs-specific options")
	case req.Voice != "" || req.LanguageCode != "" || req.Speed != 0 || req.LyricsOptimizerSet:
		return fmt.Errorf("ChatGPT Sound does not support Venice-specific options")
	case strings.TrimSpace(req.LyricsPrompt) != "" || req.ForceInstrumentalSet:
		return fmt.Errorf("ChatGPT Sound does not support --lyrics or --force-instrumental; describe the sound in the prompt or use --sections-file")
	}
	return nil
}

func resolveChatGPTDuration(req Request) (float64, error) {
	d := req.Duration
	if !req.DurationSet && d == 0 {
		if req.DurationSeconds != 0 {
			d = float64(req.DurationSeconds)
		} else {
			d = chatGPTSoundDefaultDuration
		}
	}
	sec, err := soundproto.NormalizeSeconds(d)
	if err != nil {
		return 0, fmt.Errorf("ChatGPT Sound --duration: %w", err)
	}
	return sec, nil
}

func parseChatGPTSeed(raw string) (*int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || soundproto.ValidateSeed(n) != nil {
		return nil, fmt.Errorf("ChatGPT Sound --seed must be an integer from 0 to %d", soundproto.MaxSeed)
	}
	return &n, nil
}

func parseChatGPTSections(raw json.RawMessage, maxSeconds float64) ([]soundproto.Section, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var sections []soundproto.Section
	if trimmed[0] == '{' {
		var wrapper struct {
			Sections []soundproto.Section `json:"sections"`
		}
		if err := jsonv2.Unmarshal(trimmed, &wrapper, jsonv2.RejectUnknownMembers(true)); err != nil {
			return nil, fmt.Errorf("decode --sections-file: %w", err)
		}
		sections = wrapper.Sections
	} else {
		if err := jsonv2.Unmarshal(trimmed, &sections, jsonv2.RejectUnknownMembers(true)); err != nil {
			return nil, fmt.Errorf("decode --sections-file: %w", err)
		}
	}
	if len(sections) == 0 {
		return nil, fmt.Errorf("--sections-file must contain at least one section")
	}
	return soundproto.ValidateSections(sections, maxSeconds)
}

func validateExtendFilePath(path string) error {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".dat", ".latents":
	default:
		return fmt.Errorf("--extend requires a paired .dat continuation file, not %q", filepath.Base(path))
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat --extend file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("--extend path is not a regular file")
	}
	if info.Size() == 0 {
		return fmt.Errorf("--extend continuation file is empty")
	}
	if info.Size() > chatGPTSoundMaxContBytes {
		return fmt.Errorf("--extend continuation file exceeds %d byte limit", chatGPTSoundMaxContBytes)
	}
	return nil
}

type soundRetryableError struct {
	err        error
	retryAfter time.Duration
}

func (e *soundRetryableError) Error() string { return e.err.Error() }
func (e *soundRetryableError) Unwrap() error { return e.err }

func unwrapRetryableError(err error) error {
	var re *soundRetryableError
	if errors.As(err, &re) {
		return re.err
	}
	return err
}

type soundResourceLink struct {
	URL  string
	Size int64
}

type soundMCPOutcome struct {
	wav           *soundResourceLink
	continuation  *soundResourceLink
	taskID        string
	unknownStatus bool
	terminalErr   error
}

type soundMCPResponse struct {
	ID     json.RawMessage `json:"id"`
	Error  *soundRPCError  `json:"error"`
	Result *soundMCPResult `json:"result"`
}

type soundRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type soundMCPResult struct {
	IsError           bool           `json:"isError"`
	Content           []soundMCPItem `json:"content"`
	StructuredContent map[string]any `json:"structuredContent"`
}

type soundMCPItem struct {
	Type     string         `json:"type"`
	Name     string         `json:"name"`
	URI      string         `json:"uri"`
	MimeType string         `json:"mimeType"`
	Size     int64          `json:"size"`
	Text     string         `json:"text"`
	Meta     map[string]any `json:"_meta"`
}

func (p *ChatGPTProvider) callMCP(ctx context.Context, rpcID int, toolName string, args map[string]any, debug bool) (*soundMCPOutcome, error) {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      rpcID,
		"method":  "tools/call",
		"params":  map[string]any{"name": toolName, "arguments": args},
	})
	if err != nil {
		return nil, fmt.Errorf("encode ChatGPT Sound request: %w", err)
	}
	endpoint := p.baseURL + "/ps/mcp"
	if debug {
		debugLog("ChatGPT Sound Request", "POST %s tool=%s", endpoint, toolName)
	}
	resp, err := p.sendAuthenticatedJSON(ctx, endpoint, payload, "application/json, text/event-stream")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	if debug {
		debugLog("ChatGPT Sound Response", "status=%d content-type=%s", resp.StatusCode, normalizeMime(ct))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, p.classifySoundHTTPError(resp)
	}
	reply, err := readSoundMCPReply(resp.Body, ct, rpcID)
	if err != nil {
		return nil, err
	}
	return inspectSoundMCPReply(reply), nil
}

func (p *ChatGPTProvider) doAuthenticatedJSON(ctx context.Context, endpoint string, payload []byte, accept string, debug bool, responseLabel string) ([]byte, string, error) {
	resp, err := p.sendAuthenticatedJSON(ctx, endpoint, payload, accept)
	if err != nil {
		return nil, "", unwrapRetryableError(err)
	}
	defer resp.Body.Close()
	data, readErr := readBoundedBody(resp.Body, chatGPTSoundMaxMCPBytes)
	ct := resp.Header.Get("Content-Type")
	if debug {
		debugLog(responseLabel, "status=%d content-type=%s bytes=%d", resp.StatusCode, normalizeMime(ct), len(data))
	}
	if readErr != nil {
		return nil, "", fmt.Errorf("read ChatGPT Sound response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", unwrapRetryableError(p.classifySoundHTTPError(resp))
	}
	return data, ct, nil
}

func (p *ChatGPTProvider) sendAuthenticatedJSON(ctx context.Context, endpoint string, payload []byte, accept string) (*http.Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if !p.delegated && p.creds.IsExpired() {
			if err := refreshChatGPTMusicCreds(p.creds); err != nil {
				return nil, chatGPTMusicRefreshError(p.creds, err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("build ChatGPT Sound request: %w", err)
		}
		p.applyAuthHeaders(req, accept)
		resp, err := proxyclient.Do(p.client, req)
		if err != nil {
			sanitized := sanitizeTransportError("ChatGPT Sound request", err)
			if errors.Is(sanitized, context.Canceled) || errors.Is(sanitized, context.DeadlineExceeded) {
				return nil, sanitized
			}
			return nil, &soundRetryableError{err: sanitized}
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			retry, authErr := p.handleUnauthorized(resp)
			if authErr != nil {
				return nil, authErr
			}
			if retry {
				continue
			}
		}
		return resp, nil
	}
	return nil, fmt.Errorf("ChatGPT Sound authentication failed (HTTP 401)")
}

func (p *ChatGPTProvider) applyAuthHeaders(req *http.Request, accept string) {
	req.Header.Set("Authorization", "Bearer "+p.creds.AccessToken)
	if accountID := strings.TrimSpace(p.creds.AccountID); accountID != "" {
		req.Header.Set("ChatGPT-Account-ID", accountID)
	}
	req.Header.Set("originator", "term-llm")
	req.Header.Set("User-Agent", buildinfo.UserAgent())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
}

func (p *ChatGPTProvider) handleUnauthorized(resp *http.Response) (bool, error) {
	if p.delegated {
		switch resp.Header.Get("X-Term-LLM-Proxy-Upstream-Auth") {
		case "refreshed":
			return true, nil
		case "refresh-limited":
			return false, fmt.Errorf("ChatGPT Sound proxy account refresh is temporarily rate limited (HTTP 401)")
		case "login-required":
			return false, fmt.Errorf("ChatGPT Sound proxy account requires re-authentication (HTTP 401)")
		default:
			return false, fmt.Errorf("ChatGPT Sound rejected the request (HTTP 401); check proxy access and Sound availability")
		}
	}
	rejected := p.creds.AccessToken
	if err := refreshRejectedChatGPTMusicCreds(p.creds, rejected); err != nil {
		return false, chatGPTMusicRefreshError(p.creds, err)
	}
	if p.creds.AccessToken == rejected {
		return false, fmt.Errorf("ChatGPT Sound rejected the session (HTTP 401); %s again", chatGPTLoginHint)
	}
	return true, nil
}

func (p *ChatGPTProvider) classifySoundHTTPError(resp *http.Response) error {
	if p.delegated && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusBadGateway) {
		msg := fmt.Errorf("ChatGPT Sound proxy request failed (HTTP %d); update term-llm proxy and ensure the chatgpt-backend route allowlist includes POST /ps/mcp (alongside GET /wham/usage and POST /transcribe)", resp.StatusCode)
		if resp.StatusCode == http.StatusBadGateway {
			return &soundRetryableError{err: msg, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
		}
		return msg
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("ChatGPT Sound rejected the request (HTTP %d); check ChatGPT login and Sound access", resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		msg := fmt.Errorf("ChatGPT Sound usage limit reached (HTTP 429)")
		if retryAfter > 0 {
			msg = fmt.Errorf("ChatGPT Sound usage limit reached (HTTP 429); retry in %ds", int(retryAfter.Seconds()))
		}
		return &soundRetryableError{err: msg, retryAfter: retryAfter}
	case resp.StatusCode >= 500:
		return &soundRetryableError{
			err:        fmt.Errorf("ChatGPT Sound request failed (HTTP %d)", resp.StatusCode),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	default:
		return fmt.Errorf("ChatGPT Sound request failed (HTTP %d)", resp.StatusCode)
	}
}

func parseRetryAfter(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(s); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

func readSoundMCPReply(r io.Reader, contentType string, wantID int) (*soundMCPResponse, error) {
	if strings.EqualFold(normalizeMime(contentType), "text/event-stream") {
		return readSoundSSEReply(io.LimitReader(r, chatGPTSoundMaxMCPBytes), wantID)
	}
	body, err := readBoundedBody(r, chatGPTSoundMaxMCPBytes)
	if err != nil {
		return nil, fmt.Errorf("read ChatGPT Sound response: %w", err)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty ChatGPT Sound MCP response")
	}
	if trimmed[0] != '{' {
		return readSoundSSEReply(bytes.NewReader(trimmed), wantID)
	}
	var reply soundMCPResponse
	if err := json.Unmarshal(trimmed, &reply); err != nil {
		return nil, fmt.Errorf("invalid ChatGPT Sound MCP JSON response")
	}
	if !matchesRPCID(reply.ID, wantID) {
		return nil, fmt.Errorf("unexpected ChatGPT Sound MCP response id")
	}
	return &reply, nil
}

// readSoundSSEReply streams SSE events and returns immediately once the matching JSON-RPC id arrives.
func readSoundSSEReply(r io.Reader, wantID int) (*soundMCPResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), chatGPTSoundMaxMCPBytes)
	var dataLines []string
	flush := func() *soundMCPResponse {
		if len(dataLines) == 0 {
			return nil
		}
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if raw == "" || raw == "[DONE]" {
			return nil
		}
		var reply soundMCPResponse
		if json.Unmarshal([]byte(raw), &reply) == nil && matchesRPCID(reply.ID, wantID) {
			return &reply
		}
		return nil
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if reply := flush(); reply != nil {
				return reply, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if reply := flush(); reply != nil {
		return reply, nil
	}
	return nil, fmt.Errorf("invalid ChatGPT Sound MCP event stream response")
}

func matchesRPCID(raw json.RawMessage, want int) bool {
	var n int
	if err := json.Unmarshal(bytes.TrimSpace(raw), &n); err == nil {
		return n == want
	}
	var s string
	if err := json.Unmarshal(bytes.TrimSpace(raw), &s); err == nil {
		return s == strconv.Itoa(want)
	}
	return false
}

func inspectSoundMCPReply(reply *soundMCPResponse) *soundMCPOutcome {
	out := &soundMCPOutcome{}
	if reply == nil {
		out.terminalErr = fmt.Errorf("invalid ChatGPT Sound MCP response")
		return out
	}
	if reply.Error != nil {
		out.terminalErr = classifySoundErrorText(reply.Error.Message)
		return out
	}
	if reply.Result == nil {
		out.terminalErr = fmt.Errorf("ChatGPT Sound MCP response missing result")
		return out
	}
	var textParts []string
	for _, item := range reply.Result.Content {
		if item.Text != "" {
			textParts = append(textParts, item.Text)
		}
		if item.Type != "resource_link" {
			continue
		}
		dlURL, _ := item.Meta["openai/downloadUrl"].(string)
		if dlURL == "" {
			continue
		}
		link := &soundResourceLink{URL: dlURL, Size: item.Size}
		lowerName := strings.ToLower(item.Name)
		lowerMime := strings.ToLower(normalizeMime(item.MimeType))
		switch {
		case out.wav == nil && (strings.HasSuffix(lowerName, ".wav") || strings.Contains(lowerMime, "wav")):
			out.wav = link
		case out.continuation == nil && (strings.HasSuffix(lowerName, ".dat") || strings.HasSuffix(lowerName, ".latents") || (lowerMime == "application/octet-stream" && strings.HasPrefix(item.URI, "sediment://"))):
			out.continuation = link
		}
	}
	combinedText := strings.Join(textParts, " ")
	// RPC error, isError, and terminal structured status fail even if links are present.
	if reply.Result.IsError {
		out.wav, out.continuation = nil, nil
		out.terminalErr = classifySoundErrorText(combinedText)
		return out
	}
	status := strings.ToLower(extractStructuredString(reply.Result.StructuredContent, "status"))
	if termErr := classifyStructuredStatusError(status); termErr != nil {
		out.wav, out.continuation = nil, nil
		out.terminalErr = termErr
		return out
	}
	if isUnfinishedSoundStatus(status) {
		out.wav, out.continuation = nil, nil
		out.taskID = extractTaskID(reply.Result.StructuredContent, combinedText)
		out.unknownStatus = status == "unknown"
		return out
	}
	if out.wav != nil {
		return out
	}
	out.taskID = extractTaskID(reply.Result.StructuredContent, combinedText)
	if err := classifySoundTextFailure(combinedText); err != nil {
		out.terminalErr = err
		return out
	}
	if strings.Contains(strings.ToLower(combinedText), "unconfirmed") {
		out.terminalErr = fmt.Errorf("ChatGPT Sound submission was unconfirmed; no duplicate task was started")
		return out
	}
	return out
}

func isUnfinishedSoundStatus(status string) bool {
	switch status {
	case "pending", "in_progress", "queued", "processing", "running", "unknown":
		return true
	default:
		return false
	}
}

func classifyStructuredStatusError(status string) error {
	switch status {
	case "moderation_blocked", "content_policy_violation", "blocked":
		return fmt.Errorf("Sound blocked this clip")
	case "rejected", "denied":
		return fmt.Errorf("ChatGPT Sound rejected the request")
	case "resource_exhausted":
		return fmt.Errorf("ChatGPT Sound is busy or rate limited")
	case "unconfirmed":
		return fmt.Errorf("ChatGPT Sound submission was unconfirmed; no duplicate task was started")
	case "failed", "cancelled", "canceled", "expired", "error":
		return fmt.Errorf("ChatGPT Sound generation %s", status)
	default:
		return nil
	}
}

func classifySoundErrorText(text string) error {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "moderation_blocked") || strings.Contains(lower, "content_policy_violation"):
		return fmt.Errorf("Sound blocked this clip")
	case strings.Contains(lower, "resource_exhausted") || strings.Contains(lower, "quota") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "usage limit") || strings.Contains(lower, "too many requests"):
		return fmt.Errorf("ChatGPT Sound usage limit reached")
	default:
		return fmt.Errorf("ChatGPT Sound rejected the request; check account access and prompt")
	}
}

func classifySoundTextFailure(text string) error {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "moderation_blocked"):
		return fmt.Errorf("Sound blocked this clip")
	case strings.Contains(lower, "resource_exhausted"):
		return fmt.Errorf("ChatGPT Sound is busy or rate limited")
	case strings.Contains(lower, "failed") || strings.Contains(lower, "cancelled") || strings.Contains(lower, "canceled") || strings.Contains(lower, "expired"):
		return fmt.Errorf("ChatGPT Sound returned no downloadable WAV")
	default:
		return nil
	}
}

func extractStructuredString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func extractTaskID(structured map[string]any, text string) string {
	if id := extractStructuredString(structured, "task_id"); id != "" {
		return id
	}
	if m := soundTaskIDPattern.FindString(text); m != "" {
		return m
	}
	var parsed struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &parsed); err == nil && strings.TrimSpace(parsed.TaskID) != "" {
		return strings.TrimSpace(parsed.TaskID)
	}
	return ""
}

func (p *ChatGPTProvider) materializeResult(ctx context.Context, outcome *soundMCPOutcome, includeContinuation, debug bool) (*Result, error) {
	wav, err := p.downloadSignedAsset(ctx, outcome.wav, chatGPTSoundMaxWAVBytes, "WAV", debug)
	if err != nil {
		return nil, err
	}
	if err := validateWAVBytes(wav); err != nil {
		return nil, err
	}
	res := &Result{Data: wav, MimeType: "audio/wav", Format: "wav"}
	if includeContinuation && outcome.continuation != nil {
		cont, err := p.downloadSignedAsset(ctx, outcome.continuation, chatGPTSoundMaxContBytes, "continuation", debug)
		if err != nil {
			// Keep the valid WAV and report a sanitized warning rather than losing the clip.
			res.ContinuationWarning = "paired continuation download failed; WAV was saved without a continuation file"
			return res, nil
		}
		res.ContinuationData = cont
	}
	return res, nil
}

func (p *ChatGPTProvider) downloadSignedAsset(ctx context.Context, link *soundResourceLink, maxBytes int64, label string, debug bool) ([]byte, error) {
	if link == nil || strings.TrimSpace(link.URL) == "" {
		return nil, fmt.Errorf("ChatGPT Sound %s download URL missing", label)
	}
	if link.Size < 0 || link.Size > maxBytes {
		return nil, fmt.Errorf("ChatGPT Sound %s exceeds size limit", label)
	}
	u, err := url.Parse(link.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid ChatGPT Sound %s download URL", label)
	}
	validate := p.validateSignedURLFn
	if validate == nil {
		validate = validateSoundSignedURL
	}
	if err := validate(u); err != nil {
		return nil, fmt.Errorf("ChatGPT Sound %s download blocked: %w", label, err)
	}
	// Signed asset URLs never receive OAuth headers, custom gateway headers, or redirects.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("build ChatGPT Sound %s download request", label)
	}
	resp, err := p.downloadClient.Do(req)
	if err != nil {
		return nil, sanitizeTransportError("ChatGPT Sound "+label+" download", err)
	}
	defer resp.Body.Close()
	if debug {
		debugLog("ChatGPT Sound Asset Download", "asset=%s status=%d", label, resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("ChatGPT Sound %s download refused unexpected redirect (HTTP %d)", label, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ChatGPT Sound %s download failed (HTTP %d)", label, resp.StatusCode)
	}
	limit := maxBytes
	if link.Size > 0 && link.Size < limit {
		limit = link.Size
	}
	data, err := readBoundedBody(resp.Body, limit)
	if err != nil {
		return nil, fmt.Errorf("read ChatGPT Sound %s download: %w", label, err)
	}
	if link.Size > 0 && int64(len(data)) != link.Size {
		return nil, fmt.Errorf("ChatGPT Sound %s download was incomplete", label)
	}
	return data, nil
}

func validateSoundSignedURL(u *url.URL) error {
	if u == nil || u.Scheme != "https" || u.Port() != "" || u.User != nil {
		return fmt.Errorf("unrecognized signed asset URL")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return fmt.Errorf("unrecognized signed asset host")
	}
	for _, suffix := range []string{"oaiusercontent.com", "blob.core.windows.net", "openai.com", "chatgpt.com"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return nil
		}
	}
	return fmt.Errorf("unrecognized signed asset host")
}

func validateWAVBytes(wav []byte) error {
	if len(wav) < 44 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return fmt.Errorf("ChatGPT Sound returned invalid WAV data")
	}
	return nil
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d byte limit", limit)
	}
	return data, nil
}

func sanitizeTransportError(op string, err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return fmt.Errorf("%s failed: %v", op, ue.Err)
	}
	return fmt.Errorf("%s failed", op)
}

// ContinuationPathForOutput returns the paired private .dat path beside a WAV output path.
func ContinuationPathForOutput(outputPath string) string {
	ext := filepath.Ext(outputPath)
	if ext == "" {
		return outputPath + ".dat"
	}
	return strings.TrimSuffix(outputPath, ext) + ".dat"
}

// ValidateChatGPTOutputTarget rejects .dat/.latents audio output targets and collisions with --extend input.
func ValidateChatGPTOutputTarget(outputPath, extendPath string) error {
	if outputPath == "" || outputPath == "-" {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(outputPath))
	if ext == ".dat" || ext == ".latents" {
		return fmt.Errorf("ChatGPT Sound audio output path cannot use %s; choose a .wav path", ext)
	}
	if extendPath != "" && samePath(ContinuationPathForOutput(outputPath), extendPath) {
		return fmt.Errorf("--output would collide with the --extend input continuation file; choose a different output path")
	}
	return nil
}

// WriteContinuationExclusive writes private 0600 continuation bytes without overwriting existing files.
func WriteContinuationExclusive(path string, data []byte) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileprivacy.FileMode)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil && errB == nil && filepath.Clean(absA) == filepath.Clean(absB) {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}
