package proxy

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/app/proxy/debugtext"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/awsauth"
)

// Each page reads at most 1 MiB and renders at most 256 verified frames. Cursors
// are wire offsets, not text lengths. Never resynchronize after broken framing.
func previewEventStream(r io.ReaderAt, offset, total, limit int64) (string, int64) {
	if limit <= 0 || offset < 0 || offset >= total {
		return "", max(0, total)
	}
	budget := int(min(limit, debugPreviewLimit))
	end := offset + min(total-offset, usagetap.MaxEventBytes)
	reader := bufio.NewReader(io.NewSectionReader(r, offset, end-offset))
	decoder := awsauth.NewEventStreamDecoder(reader)
	var out strings.Builder
	stop := func(issue string) (string, int64) {
		note := fmt.Sprintf("@%d %s; use Raw bytes to inspect the capture.\n", offset, issue)
		return debugtext.Finish(out.String(), note, budget), total
	}
	for n := 0; n < 256 && offset < total && out.Len() < budget; n++ {
		if end < total && end-offset < 16 {
			break
		}
		// Check the declared size before the AWS decoder allocates a frame. Peek
		// leaves these same bytes in place for prelude and message CRC checks.
		header, err := reader.Peek(4)
		if err != nil {
			return stop("truncated EventStream header")
		}
		size := int64(binary.BigEndian.Uint32(header))
		if size < 16 || size > usagetap.MaxEventBytes {
			return stop("invalid or oversized EventStream frame")
		}
		if size > total-offset {
			return stop("truncated EventStream frame")
		}
		if size > end-offset {
			break // This frame needs a fresh page's read budget.
		}
		msg, err := decoder.Next()
		if err != nil {
			return stop("invalid EventStream frame or checksum")
		}
		line := fmt.Sprintf("[%d..%d) %s\n", offset, offset+size, eventStreamDetail(msg))
		if len(line) > budget-out.Len() {
			if out.Len() > 0 {
				break
			}
			return debugtext.Finish(line, "[preview output truncated]\n", budget), offset + size
		}
		out.WriteString(line)
		offset += size
	}
	return out.String(), offset
}

func eventStreamDetail(msg awsauth.EventStreamMessage) string {
	kind, _ := msg.Header(":message-type")
	payload := msg.Payload
	var label string
	switch kind {
	case "event":
		typ, _ := msg.Header(":event-type")
		label = fmt.Sprintf("event %q", typ)
		if typ == "chunk" {
			var ok bool
			payload, ok = usagetap.BedrockChunkBytes(payload)
			if !ok {
				return "invalid Bedrock chunk; use Raw bytes to inspect the capture."
			}
		}
	case "exception":
		typ, _ := msg.Header(":exception-type")
		label = fmt.Sprintf("exception %q", typ)
	case "error":
		code, _ := msg.Header(":error-code")
		message, _ := msg.Header(":error-message")
		label = fmt.Sprintf("error %q: %q", code, message)
	default:
		return "unknown EventStream message; use Raw bytes to inspect the capture."
	}
	if len(payload) > debugPreviewLimit || !utf8.Valid(payload) {
		return label + ": binary or oversized payload; use Raw bytes to inspect the capture."
	}
	return label + "\n" + debugtext.Format(payload)
}
