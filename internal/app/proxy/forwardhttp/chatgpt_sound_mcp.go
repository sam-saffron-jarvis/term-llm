package forwardhttp

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/soundproto"
)

type soundMCPInboundEnvelope struct {
	JSONRPC string                 `json:"jsonrpc"`
	ID      jsontext.Value         `json:"id"`
	Method  string                 `json:"method"`
	Params  *soundMCPInboundParams `json:"params"`
}

type soundMCPInboundParams struct {
	Name      string         `json:"name"`
	Arguments jsontext.Value `json:"arguments"`
}

type soundMCPOutboundEnvelope struct {
	JSONRPC string                 `json:"jsonrpc"`
	ID      any                    `json:"id"`
	Method  string                 `json:"method"`
	Params  soundMCPOutboundParams `json:"params"`
}

type soundMCPOutboundParams struct {
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
}

type soundGenerateArgs struct {
	Caption  *soundproto.Caption  `json:"caption"`
	Seconds  *float64             `json:"seconds"`
	Sections []soundproto.Section `json:"sections,omitempty"`
	Seed     *int64               `json:"seed,omitempty"`
}

type soundResultArgs struct {
	TaskID string `json:"task_id"`
}

// SanitizeChatGPTSoundMCP validates and rebuilds a bounded typed JSON-RPC 2.0
// tools/call envelope restricted to sound.generate_audio and sound.get_audio_result.
// Go's encoding/json/v2 rejects duplicate keys, trailing tokens, batches, and unknown fields.
func SanitizeChatGPTSoundMCP(w http.ResponseWriter, r *http.Request, maxBody int64, deadline time.Time) ([]byte, int, string) {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	encoding := strings.TrimSpace(strings.Join(r.Header.Values("Content-Encoding"), ","))
	if err != nil || media != "application/json" || !validJSONContentTypeParams(params) || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return nil, http.StatusUnsupportedMediaType, "ChatGPT Sound MCP requires an uncompressed application/json body"
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(deadline)
	defer controller.SetReadDeadline(time.Time{})

	limit := min(maxBody, int64(soundproto.MaxMCPBodyBytes))
	if limit <= 0 {
		limit = soundproto.MaxMCPBodyBytes
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, http.StatusRequestEntityTooLarge, "ChatGPT Sound MCP request body too large"
		}
		return nil, http.StatusBadRequest, "ChatGPT Sound MCP request body could not be read"
	}
	return RebuildChatGPTSoundMCP(body)
}

// RebuildChatGPTSoundMCP validates raw JSON bytes and returns a freshly marshaled
// canonical envelope containing only allowed Sound MCP methods and arguments.
func RebuildChatGPTSoundMCP(body []byte) ([]byte, int, string) {
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, http.StatusBadRequest, "ChatGPT Sound MCP requires a single JSON object (batches are not allowed)"
	}
	var env soundMCPInboundEnvelope
	if err := jsonv2.Unmarshal(body, &env, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, http.StatusBadRequest, "invalid ChatGPT Sound MCP request envelope"
	}
	if env.JSONRPC != "2.0" {
		return nil, http.StatusBadRequest, "ChatGPT Sound MCP requires jsonrpc 2.0"
	}
	id, err := parseSoundRPCID(env.ID)
	if err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}
	if env.Method != "tools/call" {
		return nil, http.StatusForbidden, "ChatGPT Sound MCP only allows tools/call"
	}
	if env.Params == nil {
		return nil, http.StatusBadRequest, "ChatGPT Sound MCP requires params"
	}
	var rebuiltArgs any
	switch env.Params.Name {
	case "sound.generate_audio":
		rebuiltArgs, err = rebuildSoundGenerateArgs(env.Params.Arguments)
	case "sound.get_audio_result":
		rebuiltArgs, err = rebuildSoundResultArgs(env.Params.Arguments)
	default:
		return nil, http.StatusForbidden, "ChatGPT Sound MCP only allows sound.generate_audio and sound.get_audio_result"
	}
	if err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}
	out, err := jsonv2.Marshal(soundMCPOutboundEnvelope{
		JSONRPC: "2.0",
		ID:      id,
		Method:  "tools/call",
		Params:  soundMCPOutboundParams{Name: env.Params.Name, Arguments: rebuiltArgs},
	})
	if err != nil {
		return nil, http.StatusBadRequest, "failed to encode ChatGPT Sound MCP envelope"
	}
	return out, 0, ""
}

func validJSONContentTypeParams(params map[string]string) bool {
	for k, v := range params {
		if !strings.EqualFold(k, "charset") || !strings.EqualFold(v, "utf-8") {
			return false
		}
	}
	return true
}

func parseSoundRPCID(raw jsontext.Value) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("ChatGPT Sound MCP requires id")
	}
	if trimmed[0] == '"' {
		var s string
		if err := jsonv2.Unmarshal(trimmed, &s); err != nil || len(s) == 0 || len(s) > 64 {
			return nil, fmt.Errorf("invalid ChatGPT Sound MCP string id")
		}
		for i := 0; i < len(s); i++ {
			if s[i] < 0x21 || s[i] > 0x7e {
				return nil, fmt.Errorf("invalid ChatGPT Sound MCP string id")
			}
		}
		return s, nil
	}
	var n int64
	if err := jsonv2.Unmarshal(trimmed, &n); err != nil || n < 1 || n > soundproto.MaxSeed {
		return nil, fmt.Errorf("invalid ChatGPT Sound MCP numeric id")
	}
	return n, nil
}

func rebuildSoundGenerateArgs(raw jsontext.Value) (soundGenerateArgs, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
		return soundGenerateArgs{}, fmt.Errorf("sound.generate_audio requires an arguments object")
	}
	var in soundGenerateArgs
	if err := jsonv2.Unmarshal(raw, &in, jsonv2.RejectUnknownMembers(true)); err != nil {
		return soundGenerateArgs{}, fmt.Errorf("invalid sound.generate_audio arguments")
	}
	if in.Caption == nil {
		return soundGenerateArgs{}, fmt.Errorf("sound.generate_audio requires caption.description")
	}
	desc, err := soundproto.ValidateCaption(in.Caption.Description)
	if err != nil {
		return soundGenerateArgs{}, err
	}
	if in.Seconds == nil {
		return soundGenerateArgs{}, fmt.Errorf("sound.generate_audio requires seconds")
	}
	sec, err := soundproto.NormalizeSeconds(*in.Seconds)
	if err != nil {
		return soundGenerateArgs{}, err
	}
	if in.Seed != nil {
		if err := soundproto.ValidateSeed(*in.Seed); err != nil {
			return soundGenerateArgs{}, err
		}
	}
	sections, err := soundproto.ValidateSections(in.Sections, sec)
	if err != nil {
		return soundGenerateArgs{}, err
	}
	out := soundGenerateArgs{
		Caption:  &soundproto.Caption{Description: desc},
		Seconds:  &sec,
		Sections: sections,
	}
	if in.Seed != nil {
		seed := *in.Seed
		out.Seed = &seed
	}
	return out, nil
}

func rebuildSoundResultArgs(raw jsontext.Value) (soundResultArgs, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
		return soundResultArgs{}, fmt.Errorf("sound.get_audio_result requires an arguments object")
	}
	var in soundResultArgs
	if err := jsonv2.Unmarshal(raw, &in, jsonv2.RejectUnknownMembers(true)); err != nil {
		return soundResultArgs{}, fmt.Errorf("invalid sound.get_audio_result arguments")
	}
	if !soundproto.ValidTaskID(in.TaskID) {
		return soundResultArgs{}, fmt.Errorf("invalid sound.get_audio_result task_id")
	}
	return soundResultArgs{TaskID: in.TaskID}, nil
}
