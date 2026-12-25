package image

import (
	"bytes"
	"fmt"
	"image/gif"
	"net/http"
)

func generationResult(options *GIFOptions, result *ImageResult, err error) (*ImageResult, error) {
	if err != nil {
		return nil, err
	}
	if options == nil {
		if http.DetectContentType(result.Data) == "image/gif" {
			return nil, fmt.Errorf("unexpected GIF for still image request")
		}
		return result, nil
	}
	result.animation, err = decodeAnimation(result.Data)
	if err != nil {
		return nil, fmt.Errorf("provider did not return a valid animated GIF: %w", err)
	}
	result.MimeType = "image/gif"
	return result, nil
}

func decodeAnimation(data []byte) (*gif.GIF, error) {
	cfg, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	// DecodeAll retains a paletted buffer per frame. Limit both the number of
	// frames and total canvas pixels before allocating any of those buffers.
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels == 0 || !withinGIFBudget(data, pixels) {
		return nil, fmt.Errorf("invalid GIF structure or animation exceeds decoding budget")
	}
	animation, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if len(animation.Image) < 2 {
		return nil, fmt.Errorf("only one frame")
	}
	return animation, nil
}

// Walk GIF blocks, skipping palettes and length-prefixed sub-blocks. The
// standard decoder above handles validation, including the compressed data.
func withinGIFBudget(data []byte, pixels int64) bool {
	paletteBytes := func(flags byte) int {
		if flags&0x80 == 0 {
			return 0
		}
		return 3 << (1 + (flags & 7))
	}
	if len(data) < 13 {
		return false
	}
	frames := 0
	for i := 13 + paletteBytes(data[10]); i < len(data); {
		switch data[i] {
		case 0x3b:
			return true // trailer
		case 0x21:
			i += 2 // extension and label
		case 0x2c: // image descriptor, optional local palette, LZW code size
			frames++
			if frames > 64 || int64(frames)*pixels > 64<<20 || len(data)-i < 10 {
				return false
			}
			i += 11 + paletteBytes(data[i+9])
		default:
			return false
		}
		for i < len(data) {
			n := int(data[i])
			i += 1 + n
			if n == 0 {
				break
			}
		}
	}
	return false
}
