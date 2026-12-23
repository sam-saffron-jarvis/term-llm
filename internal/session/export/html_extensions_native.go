//go:build !(js && wasm)

package export

import (
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

func htmlExportExtensions() []goldmark.Extender {
	return []goldmark.Extender{extension.GFM}
}
