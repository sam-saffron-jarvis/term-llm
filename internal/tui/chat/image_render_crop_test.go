package chat

import (
	"strings"
	"testing"
)

func TestKittyScrollChangesCropNotUpload(t *testing.T) {
	m := newTestChatModel(true)
	m.height = 20
	// Non-default row height catches accidental use of the terminal fallback.
	m.postFrameRenderCache = map[string]postFrameImageState{"art": {ImageID: 42, WidthCells: 6, HeightCells: 8, CellHeightPx: 17, Upload: "one-upload"}}
	art := viewportImageArtifact{Key: "art", Path: "cached.png"}
	var placement string
	for i, tt := range []struct {
		start, rows int
		crop        string
	}{
		{0, 3, ",y=0,h=51,"}, {1, 3, ",y=17,h=51,"}, {6, 3, ",y=102,h=34,"}, {0, 8, ""},
	} {
		m.beginPostFrameImageComposition()
		m.queuePostFrameViewportImage(art, 7, tt.start, tt.rows, 0)
		m.finishPostFrameImageComposition()
		seq := postFramePayloadForTest(m)
		if i == 0 {
			_, tail, _ := strings.Cut(seq, "a=p,i=42,p=")
			placement, _, _ = strings.Cut(tail, ",")
		}
		if placement == "" || !strings.Contains(seq, "a=p,i=42,p="+placement+",") || strings.Contains(seq, "one-upload") != (i == 0) || strings.Contains(seq, "a=d,") {
			t.Fatalf("step %d: expected same placement with one initial upload: %q", i, seq)
		}
		if !strings.Contains(seq, tt.crop) || (tt.crop == "" && strings.Contains(seq, ",y=")) {
			t.Fatalf("step %d: want crop %q in %q", i, tt.crop, seq)
		}
		acknowledgePostFrameForTest(t, m)
	}
}
