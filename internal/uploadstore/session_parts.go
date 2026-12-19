package uploadstore

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// PartsJSONForStorage serializes transcript parts with storage-safe media.
func PartsJSONForStorage(parts []core.Part, stripImageBase64 bool) (string, error) {
	parts, err := audioPartsForStorage(parts)
	if err != nil {
		return "", err
	}
	if stripImageBase64 {
		parts = partsForStorage(parts)
	}
	data, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func partsForStorage(parts []core.Part) []core.Part {
	var out []core.Part
	for i, part := range parts {
		switch {
		case part.Type == core.PartImage && hasImageBytes(part.ImageData) && IsUploadPath(part.ImagePath):
			image := *part.ImageData
			image.Base64 = ""
			part.ImageData = &image
		case part.Type == core.PartToolResult && part.ToolResult != nil:
			result := toolImagesForStorage(part.ToolResult)
			if result == part.ToolResult {
				continue
			}
			part.ToolResult = result
		default:
			continue
		}
		if out == nil {
			out = slices.Clone(parts)
		}
		out[i] = part
	}
	if out == nil {
		return parts
	}
	return out
}

func hasImageBytes(data *core.ToolImageData) bool {
	return data != nil && strings.TrimSpace(data.Base64) != ""
}

func toolImagesForStorage(result *core.ToolResult) *core.ToolResult {
	out := result
	for i, item := range result.ContentParts {
		if item.Type != core.ToolContentPartImageData || item.ImageData == nil {
			continue
		}
		// Only strip canonical Base64 so replay preserves the exact spelling.
		// Strict checks padding bits but still ignores CR/LF.
		encoded := item.ImageData.Base64
		if strings.ContainsAny(encoded, "\r\n") {
			continue
		}
		raw, ok := decodeImageBase64(encoded, base64.StdEncoding.Strict())
		if !ok {
			continue
		}
		path, ok := verifiedImagePath(strings.TrimSpace(item.ImagePath), item.ImageData.MediaType, raw)
		if !ok {
			continue
		}
		if out == result {
			clone := *result
			clone.ContentParts = core.CloneToolContentParts(result.ContentParts)
			out = &clone
		}
		out.ContentParts[i].ImagePath = path
		out.ContentParts[i].ImageData.Base64 = ""
	}
	return out
}
