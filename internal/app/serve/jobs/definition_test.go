package jobs

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDefinitionPreviewBounds(t *testing.T) {
	d := InspectorDefinition{ID: "job_a", RunnerType: RunnerLLM, LLM: &InspectorLLM{Instructions: strings.Repeat("界", 30000)}}
	preview, err := d.preview(d.ID)
	if err != nil || !preview.Truncated || len(preview.LLM.Instructions) > inspectorOutputBytes || !utf8.ValidString(preview.LLM.Instructions) {
		t.Fatalf("invalid instruction preview: %v", err)
	}
	if _, err = d.preview("job_b"); err == nil {
		t.Fatal("wrong job accepted")
	}
	d.Program = &InspectorProgram{Command: "unexpected"}
	if _, err = d.preview(d.ID); err == nil {
		t.Fatal("mixed runners accepted")
	}
	p := InspectorDefinition{ID: "job_p", RunnerType: RunnerProgram, Program: &InspectorProgram{Command: "tool", Args: make([]string, 300)}}
	preview, err = p.preview(p.ID)
	if err != nil || !preview.Truncated || len(preview.Program.Args) != 256 {
		t.Fatal("unbounded arguments")
	}
}
