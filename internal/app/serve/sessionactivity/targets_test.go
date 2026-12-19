package sessionactivity

import "testing"

func TestResultTargetsIncludeCancelReceipts(t *testing.T) {
	validate := func(id string) string {
		if id == "child" {
			return id
		}
		return ""
	}
	for _, name := range []string{"cancel_agent", "continue_agent"} {
		ids, targets := ResultTargets(name, `{"agent_id":"child","handle":"ak7m4","label":"Review races","status":"cancelled"}`, validate)
		if len(ids) != 1 || ids[0] != "child" || targets[0].Label != "Review races" || targets[0].Handle != "ak7m4" {
			t.Fatalf("%s targets = %v %+v", name, ids, targets)
		}
	}
	if ids, _ := ResultTargets("cancel_agent", `{"agent_id":"foreign","label":"x"}`, validate); ids != nil {
		t.Fatalf("foreign cancel projected %v", ids)
	}
	if ids, _ := ResultTargets("list_agents", `[{"agent_id":"child"}]`, validate); ids != nil {
		t.Fatalf("list_agents projected %v", ids)
	}
}
