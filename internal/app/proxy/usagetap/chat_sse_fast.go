package usagetap

import (
	"bytes"
	"encoding/json/jsontext"
	"io"
)

// tryOrdinaryChatCompletionEvent validates and observes a common Chat
// Completions SSE delta event in a single pass without allocating decoded maps.
// Any usage, finish reason, adapter field, escaped key/identity, identity
// conflict, duplicate name, invalid UTF-8, limit breach, or unexpected shape
// falls back to FeedEvent so accounting, diagnostics, and error semantics stay
// identical.
func (p *Parser) tryOrdinaryChatCompletionEvent(data []byte) bool {
	if p.finished || p.protocol != ChatCompletions || p.format != SSE || p.wsStarts != nil {
		return false
	}
	if bytes.Equal(data, []byte("[DONE]")) || (p.copilot != nil && p.copilot.sawDone) {
		return false
	}
	p.jsReader.Reset(data)
	if p.jsDec == nil {
		p.jsDec = jsontext.NewDecoder(&p.jsReader)
	} else {
		p.jsDec.Reset(&p.jsReader)
	}
	ok := p.scanOrdinaryChatCompletionEvent(p.jsDec)
	p.jsReader.Reset(nil)
	if len(data) > 4<<10 {
		p.jsDec = nil
	}
	return ok
}

func (p *Parser) scanOrdinaryChatCompletionEvent(dec *jsontext.Decoder) bool {
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return false
	}
	var hasModel, hasTier bool
	var model, tier string
	for dec.PeekKind() != '}' {
		key, ok := readSimpleJSONString(dec)
		if !ok {
			return false
		}
		if !p.scanOrdinaryChatField(dec, key, &hasModel, &model, &hasTier, &tier) {
			return false
		}
	}
	tok, err = dec.ReadToken()
	if err != nil || tok.Kind() != '}' {
		return false
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return false
	}
	p.diagnosticEventInvalid = false
	if p.venice != nil {
		p.venice.present = false
	}
	if hasModel {
		p.usage.Model = model
	}
	if hasTier {
		p.usage.Tier = tier
	}
	return true
}

func (p *Parser) scanOrdinaryChatField(dec *jsontext.Decoder, key []byte, hasModel *bool, model *string, hasTier *bool, tier *string) bool {
	switch string(key) {
	case "model":
		return readOrdinaryIdentity(dec, p.usage.Model, 128, false, hasModel, model)
	case "service_tier":
		return readOrdinaryIdentity(dec, p.usage.Tier, 64, true, hasTier, tier)
	case "usage":
		return consumeJSONNull(dec)
	case "choices":
		return skipOrdinaryChatChoices(dec)
	case "cost":
		return p.venice == nil && dec.SkipValue() == nil
	case "copilot_usage":
		return p.copilot == nil && dec.SkipValue() == nil
	default:
		return dec.SkipValue() == nil
	}
}

func readOrdinaryIdentity(dec *jsontext.Decoder, current string, limit int, allowNull bool, has *bool, dst *string) bool {
	if allowNull && dec.PeekKind() == 'n' {
		_, err := dec.ReadToken()
		return err == nil
	}
	inner, ok := readSimpleJSONString(dec)
	if !ok || len(inner) == 0 || len(inner) > limit {
		return false
	}
	if current != "" {
		return string(inner) == current
	}
	s := string(inner)
	if safeModel(s) != s {
		return false
	}
	*has, *dst = true, s
	return true
}

func consumeJSONNull(dec *jsontext.Decoder) bool {
	if dec.PeekKind() != 'n' {
		return false
	}
	_, err := dec.ReadToken()
	return err == nil
}

func readSimpleJSONString(dec *jsontext.Decoder) ([]byte, bool) {
	if dec.PeekKind() != '"' {
		return nil, false
	}
	raw, err := dec.ReadValue()
	if err != nil || len(raw) < 2 || raw[0] != '"' || bytes.IndexByte(raw, '\\') >= 0 {
		return nil, false
	}
	return raw[1 : len(raw)-1], true
}

func skipOrdinaryChatChoices(dec *jsontext.Decoder) bool {
	if dec.PeekKind() == 'n' {
		_, err := dec.ReadToken()
		return err == nil
	}
	if dec.PeekKind() != '[' {
		return false
	}
	if _, err := dec.ReadToken(); err != nil {
		return false
	}
	for n := 0; dec.PeekKind() != ']'; n++ {
		if n == 16 || !skipOrdinaryChatChoice(dec) {
			return false
		}
	}
	_, err := dec.ReadToken()
	return err == nil
}

func skipOrdinaryChatChoice(dec *jsontext.Decoder) bool {
	if dec.PeekKind() != '{' {
		return false
	}
	if _, err := dec.ReadToken(); err != nil {
		return false
	}
	for dec.PeekKind() != '}' {
		key, ok := readSimpleJSONString(dec)
		if !ok {
			return false
		}
		if string(key) == "finish_reason" {
			if !consumeJSONNull(dec) {
				return false
			}
		} else if dec.SkipValue() != nil {
			return false
		}
	}
	_, err := dec.ReadToken()
	return err == nil
}
