package soundproto

import (
	"fmt"
	"math"
	"strings"
)

const (
	MaxMCPBodyBytes      = 256 << 10
	MaxCaptionBytes      = 32 << 10
	MaxSections          = 200
	MaxSectionDescBytes  = 4096
	MaxSectionLabelBytes = 128
	MaxSeed              = int64(9007199254740991) // 2^53 - 1
)

// Caption holds the text description sent to ChatGPT Sound.
type Caption struct {
	Description string `json:"description"`
}

// Section describes a timed or throughout event in ChatGPT Sound.
type Section struct {
	Description string   `json:"description"`
	Label       string   `json:"label,omitempty"`
	Start       *float64 `json:"start,omitempty"`
	End         *float64 `json:"end,omitempty"`
	Throughout  bool     `json:"throughout,omitempty"`
}

// ValidateCaption trims and bounds a caption description.
func ValidateCaption(desc string) (string, error) {
	trimmed := strings.TrimSpace(desc)
	if trimmed == "" || len(trimmed) > MaxCaptionBytes {
		return "", fmt.Errorf("caption.description must be 1 to %d bytes", MaxCaptionBytes)
	}
	return trimmed, nil
}

// NormalizeSeconds validates 0.1..180 seconds in 0.1s tenths and returns an exact float64.
func NormalizeSeconds(seconds float64) (float64, error) {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0, fmt.Errorf("duration must be between 0.1 and 180 seconds in 0.1s increments")
	}
	tenths := math.Round(seconds * 10)
	if tenths < 1 || tenths > 1800 || math.Abs(seconds*10-tenths) > 1e-6 {
		return 0, fmt.Errorf("duration must be between 0.1 and 180 seconds in 0.1s increments")
	}
	return float64(int64(tenths)) / 10.0, nil
}

// ValidateSeed validates a Sound seed within JS safe integer range.
func ValidateSeed(seed int64) error {
	if seed < 0 || seed > MaxSeed {
		return fmt.Errorf("seed must be an integer from 0 to %d", MaxSeed)
	}
	return nil
}

// ValidateSections validates and normalizes a list of timed/throughout sections.
func ValidateSections(in []Section, maxSeconds float64) ([]Section, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > MaxSections {
		return nil, fmt.Errorf("sections exceeds maximum of %d items", MaxSections)
	}
	out := make([]Section, 0, len(in))
	var prevEnd float64
	hasTimed := false
	for i, s := range in {
		desc := strings.TrimSpace(s.Description)
		label := strings.TrimSpace(s.Label)
		if desc == "" || len(desc) > MaxSectionDescBytes {
			return nil, fmt.Errorf("section %d: description must be 1 to %d bytes", i, MaxSectionDescBytes)
		}
		if len(label) > MaxSectionLabelBytes {
			return nil, fmt.Errorf("section %d: label exceeds %d bytes", i, MaxSectionLabelBytes)
		}
		rebuilt := Section{Description: desc, Label: label}
		if s.Throughout {
			if s.Start != nil || s.End != nil {
				return nil, fmt.Errorf("section %d: throughout cannot be combined with start or end", i)
			}
			rebuilt.Throughout = true
		} else {
			if s.Start == nil || s.End == nil {
				return nil, fmt.Errorf("section %d: timed section requires start and end", i)
			}
			start, end := *s.Start, *s.End
			if math.IsNaN(start) || math.IsInf(start, 0) || math.IsNaN(end) || math.IsInf(end, 0) {
				return nil, fmt.Errorf("section %d: start and end must be finite numbers", i)
			}
			if start < 0 || end <= start || end > maxSeconds+1e-6 {
				return nil, fmt.Errorf("section %d: require 0 <= start < end <= duration (%.1fs)", i, maxSeconds)
			}
			if hasTimed && start < prevEnd-1e-6 {
				return nil, fmt.Errorf("section %d: timed sections must be ordered without overlaps", i)
			}
			prevEnd = end
			hasTimed = true
			rebuilt.Start = &start
			rebuilt.End = &end
		}
		out = append(out, rebuilt)
	}
	return out, nil
}

// ValidTaskID reports whether id matches the safe Sound task ID charset and length.
func ValidTaskID(id string) bool {
	if len(id) < 8 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
