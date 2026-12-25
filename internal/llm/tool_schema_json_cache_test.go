package llm

import (
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type countingSchemaValue struct {
	count *int
}

func (v countingSchemaValue) MarshalJSON() ([]byte, error) {
	*v.count = *v.count + 1
	return []byte(`"counted"`), nil
}

func TestToolSchemaJSONCacheReusesImmutableSchema(t *testing.T) {
	marshalCount := 0
	schema := map[string]interface{}{
		"type":       "object",
		"properties": map[string]interface{}{},
		"x-count":    countingSchemaValue{count: &marshalCount},
	}
	specs := []core.ToolSpec{{Name: "cached", Description: "cached schema", Schema: schema}}

	compatTools, err := opencompat.BuildCompatTools(specs)
	must.NoErr(t, err, "buildCompatTools first call")
	if len(compatTools) != 1 || len(compatTools[0].Function.Parameters) == 0 {
		t.Fatalf("buildCompatTools returned empty parameters: %#v", compatTools)
	}

	compatTools, err = opencompat.BuildCompatTools(specs)
	must.NoErr(t, err, "buildCompatTools second call")
	if len(compatTools) != 1 || len(compatTools[0].Function.Parameters) == 0 {
		t.Fatalf("buildCompatTools returned empty cached parameters: %#v", compatTools)
	}

	if marshalCount != 1 {
		t.Fatalf("schema marshaled %d times, want 1", marshalCount)
	}
}
