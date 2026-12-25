package ui

import (
	"regexp"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// stripANSI removes ANSI escape codes from a string for test comparisons
var ansiRegex = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string {
	return ansiRegex.ReplaceAllString(s, "")
}

func TestTextSegmentRenderer_BasicBold(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	err = renderer.Write("**bold**\n\n")
	must.NoErr(t, err, "Failed to write")

	err = renderer.Flush()
	must.NoErr(t, err, "Failed to flush")

	output := renderer.Rendered()

	// Check that ** markers are gone (bold was rendered)
	if strings.Contains(output, "**") {
		t.Errorf("Expected ** markers to be removed, got: %q", output)
	}
	if !strings.Contains(output, "bold") {
		t.Errorf("Expected 'bold' in output, got: %q", output)
	}
}

func TestTextSegmentRenderer_Streaming(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	// Simulate streaming chunks
	chunks := []string{"# Head", "ing\n\n", "Some ", "text.\n\n"}
	for _, chunk := range chunks {
		err = renderer.Write(chunk)
		if err != nil {
			t.Fatalf("Failed to write chunk %q: %v", chunk, err)
		}
	}

	err = renderer.Flush()
	must.NoErr(t, err, "Failed to flush")

	output := renderer.Rendered()
	plainOutput := stripANSI(output)

	// Should contain the heading content
	if !strings.Contains(plainOutput, "Heading") {
		t.Errorf("Expected 'Heading' in output, got: %q", plainOutput)
	}
	// Should contain the text
	if !strings.Contains(plainOutput, "Some text") {
		t.Errorf("Expected 'Some text' in output, got: %q", plainOutput)
	}
}

func TestTextSegmentRenderer_ShowsPartialPlainTextWithoutNewline(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	must.NoErr(t, renderer.Write("Hello"), "Failed to write partial text")

	got := stripANSI(renderer.RenderedUnflushed())
	if got != "Hello" {
		t.Fatalf("RenderedUnflushed() = %q, want %q", got, "Hello")
	}
}

func TestTextSegmentRenderer_PartialMarkdownStaysVisibleAcrossSyntaxCompletion(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	must.NoErr(t, renderer.Write("Hello **wor"), "Failed to write incomplete markdown")
	if got := stripANSI(renderer.RenderedUnflushed()); got != "Hello" {
		t.Fatalf("RenderedUnflushed() after incomplete markdown = %q, want %q", got, "Hello")
	}

	must.NoErr(t, renderer.Write("ld**"), "Failed to complete markdown")
	if got := stripANSI(renderer.RenderedUnflushed()); got != "Hello world" {
		t.Fatalf("RenderedUnflushed() after markdown completion = %q, want %q", got, "Hello world")
	}
}

func TestTextSegmentRenderer_IncompleteDecorationDoesNotLeakRawPreview(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	must.NoErr(t, renderer.Write("stream **abblkjslksjlkj"), "Failed to write incomplete markdown")
	got := stripANSI(renderer.RenderedUnflushed())
	if got != "stream" {
		t.Fatalf("RenderedUnflushed() with incomplete bold = %q, want %q", got, "stream")
	}
	if committed := stripANSI(renderer.RenderedCommitted()); committed != "" {
		t.Fatalf("RenderedCommitted() with incomplete bold = %q, want empty", committed)
	}

	must.NoErr(t, renderer.Write("**"), "Failed to close markdown")
	got = stripANSI(renderer.RenderedUnflushed())
	if got != "stream abblkjslksjlkj" {
		t.Fatalf("RenderedUnflushed() after closing bold = %q, want %q", got, "stream abblkjslksjlkj")
	}
	if strings.Contains(renderer.RenderedUnflushed(), "**") {
		t.Fatalf("expected markdown markers to be rendered away after close, got %q", renderer.RenderedUnflushed())
	}
}

func TestTextSegmentRenderer_UnclosedDecorationIsNotFlushedToScrollback(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	must.NoErr(t, renderer.Write("prefix **unstable"), "Failed to write incomplete markdown")
	renderer.MarkFlushed()
	if got := stripANSI(renderer.RenderedUnflushed()); got != "prefix" {
		t.Fatalf("RenderedUnflushed() after MarkFlushed on uncommitted preview = %q, want %q", got, "prefix")
	}

	must.NoErr(t, renderer.Write("**\n\n"), "Failed to close markdown")
	if got := stripANSI(renderer.RenderedUnflushed()); !strings.Contains(got, "prefix unstable") {
		t.Fatalf("expected completed decorated text to remain unflushed, got %q", got)
	}
}

func TestTextSegmentRenderer_ChunkedListMarkerClearsStalePreview(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	must.NoErr(t, renderer.Write("1"), "Failed to write partial marker")
	if got := stripANSI(renderer.RenderedUnflushed()); got != "1" {
		t.Fatalf("RenderedUnflushed() after partial marker = %q, want %q", got, "1")
	}
	must.NoErr(t, renderer.Write(". "), "Failed to complete marker")
	if got := stripANSI(renderer.RenderedUnflushed()); got != "" {
		t.Fatalf("RenderedUnflushed() after marker-only list = %q, want empty", got)
	}
}

func TestTextSegmentRenderer_UnderscoreIdentifierStreamsAsPlainText(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	must.NoErr(t, renderer.Write("use snake_case_variable and snake__case here"), "Failed to write identifier")
	got := stripANSI(renderer.RenderedUnflushed())
	want := "use snake_case_variable and snake__case here"
	if got != want {
		t.Fatalf("RenderedUnflushed() = %q, want %q", got, want)
	}
}

func TestTextSegmentRenderer_Width(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	if renderer.Width() != 80 {
		t.Errorf("Expected width 80, got %d", renderer.Width())
	}
}

func TestTextSegmentRenderer_ResizePreservesFlushedPos(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	// Write and flush some content
	err = renderer.Write("Hello world\n\n")
	must.NoErr(t, err, "Failed to write")
	err = renderer.Flush()
	must.NoErr(t, err, "Failed to flush")

	// Mark content as flushed
	renderer.MarkFlushed()
	flushedBefore := renderer.FlushedRenderedPos()
	if flushedBefore == 0 {
		t.Fatalf("Expected flushedRenderedPos > 0 after MarkFlushed")
	}

	// RenderedUnflushed should be empty after marking flushed
	if renderer.RenderedUnflushed() != "" {
		t.Errorf("Expected empty RenderedUnflushed after MarkFlushed, got: %q", renderer.RenderedUnflushed())
	}

	// Resize to a new width — "Hello world" is short enough that the
	// re-rendered output should be identical, so the flushed boundary
	// must be preserved via common-prefix logic.
	err = renderer.Resize(100)
	must.NoErr(t, err, "Failed to resize")

	// The flushed position must still cover the unchanged prefix.
	if renderer.FlushedRenderedPos() == 0 {
		t.Errorf("Resize must not zero flushedRenderedPos when the re-rendered output matches the flushed prefix")
	}

	// RenderedUnflushed must not re-expose the already-flushed content.
	unflushed := stripANSI(renderer.RenderedUnflushed())
	if strings.Contains(unflushed, "Hello world") {
		t.Errorf("RenderedUnflushed after Resize must not duplicate already-flushed content, got: %q", unflushed)
	}
}

func TestTextSegmentRenderer_RenderedUnflushedIsANSISafeForMidEscapeOffset(t *testing.T) {
	renderer, err := NewTextSegmentRenderer(80)
	must.NoErr(t, err, "Failed to create renderer")

	must.NoErr(t, renderer.Write("1. Item with **bold** text\n2. Second item\n"), "Failed to write markdown")
	must.NoErr(t, renderer.Flush(), "Failed to flush renderer")

	output := renderer.RenderedAll()
	escapeIndex := strings.Index(output, "\x1b[")
	if escapeIndex == -1 {
		t.Fatalf("Expected ANSI sequence in rendered output, got: %q", output)
	}

	// Intentionally place the flushed offset inside an ANSI sequence parameter list.
	renderer.flushedRenderedPos = escapeIndex + 2

	unflushed := renderer.RenderedUnflushed()
	if unflushed == "" {
		t.Fatal("Expected non-empty unflushed output")
	}

	// Mid-escape slicing tends to leak fragments like "178m" on line starts.
	badFragment := regexp.MustCompile(`(^|\n)[0-9;]+m`)
	if badFragment.MatchString(unflushed) {
		t.Fatalf("Detected ANSI fragment leakage in unflushed output: %q", unflushed)
	}
}
