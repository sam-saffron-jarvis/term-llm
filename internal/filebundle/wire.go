package filebundle

import (
	"encoding/base64"
	"fmt"
)

// WireFile is a JSON file edit with base64 content.
type WireFile struct {
	Data       *string `json:"data"`
	Executable *bool   `json:"executable"`
}

// DecodeEdits decodes JSON edits; a null file is kept as a deletion.
func DecodeEdits(files map[string]*WireFile) (map[string]*Edit, error) {
	edits := make(map[string]*Edit, len(files))
	for path, input := range files {
		if input == nil {
			edits[path] = nil
			continue
		}
		if input.Data == nil {
			return nil, fmt.Errorf("%w: %q requires base64 data", ErrInvalid, path)
		}
		data, err := base64.StdEncoding.Strict().DecodeString(*input.Data)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid base64 data for %q", ErrInvalid, path)
		}
		edits[path] = &Edit{Data: data, Executable: input.Executable}
	}
	return edits, nil
}
