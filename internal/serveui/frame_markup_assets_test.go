package serveui

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// An async entry is not necessarily cold: a second static import from the
// transcript or either viewer could pull in its JS or CSS before the pencil.
func TestFrameMarkupLoadsOnlyOnIntent(t *testing.T) {
	type chunk struct {
		File           string
		Imports        []string
		DynamicImports []string
		CSS            []string
		IsDynamicEntry bool
	}
	body, err := StaticAsset("dist/asset-manifest.json")
	must.NoErr(t, err)
	graph := map[string]chunk{}
	must.NoErr(t, json.Unmarshal(body, &graph))
	const editor = "src/components/frame-markup/frame-markup-session.tsx"
	lazy := graph[editor]
	if !lazy.IsDynamicEntry || len(lazy.CSS) != 1 {
		t.Fatalf("expected lazy markup JS with its own CSS; got %+v", lazy)
	}
	const screenshot = "src/components/frame-markup/screenshot-preflight.ts"
	manual := graph[screenshot]
	if !manual.IsDynamicEntry || !slices.Contains(lazy.DynamicImports, screenshot) || slices.Contains(lazy.Imports, screenshot) {
		t.Fatal("manual screenshot validation must stay behind file selection")
	}
	const export = "src/components/frame-markup/encode-marked-frame.ts"
	encoder := graph[export]
	if !encoder.IsDynamicEntry || !slices.Contains(lazy.DynamicImports, export) || slices.Contains(lazy.Imports, export) {
		t.Fatal("PNG export must stay behind Add to draft")
	}
	markers := map[string][]byte{
		lazy.File:    []byte("term-llm:render-viewport"),
		lazy.CSS[0]:  []byte(".frame-markup-canvas"),
		manual.File:  []byte("image/webp"),
		encoder.File: []byte("PNG encoding failed."),
	}
	for asset, marker := range markers {
		data, err := StaticAsset("dist/" + asset)
		if err != nil || !bytes.Contains(data, marker) {
			t.Fatalf("expected %q in %s: %v", marker, asset, err)
		}
		if slices.Contains(PrewarmAssetPaths(), "dist/"+asset) {
			t.Errorf("markup asset %s must not prewarm", asset)
		}
	}
	seen := map[string]bool{}
	var visit func(string)
	visit = func(key string) {
		if seen[key] {
			return
		}
		seen[key] = true
		node, ok := graph[key]
		if !ok {
			t.Fatalf("missing static dependency %s", key)
		}
		for _, file := range append([]string{node.File}, node.CSS...) {
			data, err := StaticAsset("dist/" + file)
			must.NoErr(t, err)
			for asset, marker := range markers {
				if file == asset || (asset != manual.File && bytes.Contains(data, marker)) {
					t.Errorf("view-only asset %s unexpectedly contains %q", file, marker)
				}
			}
		}
		for _, dep := range node.Imports {
			visit(dep)
		}
	}
	for _, root := range []string{"src/main.tsx", "src/components/Lightbox.tsx", "src/components/html-preview.ts"} {
		visit(root)
	}
}
