// Package nativeoauth parses native OAuth requests and classifies issuer failures without exposing credentials.
package nativeoauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/url"
)

var errInvalid = errors.New("invalid OAuth payload")

type Payload struct {
	Body        []byte
	ContentType string
	object      map[string]json.RawMessage
	Form        url.Values
}

func Parse(contentType string, body []byte) (Payload, error) {
	p := Payload{Body: body}
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return p, errInvalid
	}
	p.ContentType = media
	switch media {
	case "application/json":
		// Reject duplicate top-level keys, rather than forwarding a credential that
		// the issuer could interpret differently from the one fenced in this process.
		decoder := json.NewDecoder(bytes.NewReader(body))
		token, e := decoder.Token()
		if e != nil || token != json.Delim('{') {
			return p, errInvalid
		}
		p.object = map[string]json.RawMessage{}
		for decoder.More() {
			key, e := decoder.Token()
			if e != nil {
				return p, errInvalid
			}
			name, ok := key.(string)
			if !ok {
				return p, errInvalid
			}
			if _, exists := p.object[name]; exists {
				return p, errInvalid
			}
			var value json.RawMessage
			if decoder.Decode(&value) != nil {
				return p, errInvalid
			}
			p.object[name] = value
		}
		if _, e = decoder.Token(); e != nil {
			return p, errInvalid
		}
		if decoder.Decode(new(any)) != io.EOF {
			return p, errInvalid
		}
	case "application/x-www-form-urlencoded":
		p.Form, err = url.ParseQuery(string(body))
		if err != nil {
			return p, errInvalid
		}
		for _, values := range p.Form {
			if len(values) != 1 {
				return p, errInvalid
			}
		}
	default:
		return p, errInvalid
	}
	return p, nil
}
func (p Payload) Value(key string) string {
	if p.Form != nil {
		return p.Form.Get(key)
	}
	var v string
	if json.Unmarshal(p.object[key], &v) != nil {
		return ""
	}
	return v
}
