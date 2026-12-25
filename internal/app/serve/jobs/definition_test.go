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

func TestDefinitionPreviewCredentials(t *testing.T) {
	check := func(args ...string) {
		t.Helper()
		d := InspectorDefinition{ID: "job_a", RunnerType: RunnerProgram, Program: &InspectorProgram{Command: "tool", Args: append(args, "ordinary")}}
		preview, err := d.preview(d.ID)
		if err != nil || !preview.Redacted || strings.Contains(strings.Join(preview.Program.Args, " "), "fixture") || preview.Program.Args[len(args)] != "ordinary" {
			t.Errorf("bad argument masking for %q", args)
		}
	}
	for _, flag := range []string{"--secret-key", "--secret-access-key", "--access-key", "--pass", "--pwd", "--auth", "--credentials", "--oauth2-bearer", "--api_key", "--client-secret", "--token"} {
		check(flag, "fixture")
		check(flag + "=fixture")
	}
	for _, arg := range []string{"PGPASSWORD=fixture", "DBPASSWORD=fixture", "MYSQL_PWD=fixture", "REDISCLI_AUTH=fixture", "-uuser:fixture", "-HAuthorization: Bearer fixture", "-bsid=fixture"} {
		check(arg)
	}
	d := InspectorDefinition{ID: "job_b", RunnerType: RunnerProgram, Program: &InspectorProgram{Command: `PGPASSWORD=fixture tool '-uuser:fixture' -uuser:fixture -H'Authorization: Bearer fixture' -bsid=fixture --credentials 'fixture value' --secret-access-key=fixture --date today`}}
	preview, err := d.preview(d.ID)
	if err != nil || !preview.Redacted || strings.Contains(preview.Program.Command, "fixture") || !strings.Contains(preview.Program.Command, "--date today") {
		t.Fatal("bad command masking")
	}
}
