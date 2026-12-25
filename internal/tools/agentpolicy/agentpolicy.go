package agentpolicy

import (
	"sort"

	"github.com/term-llm/term-llm/internal/session"
)

type LifecyclePolicy struct {
	Resumable   bool
	CanContinue bool
	CanSteer    bool
	Recovery    bool
	Restricted  bool
}

// For is the single continuation policy shared by list_agents, lifecycle receipts and continue_agent.
func For(record session.AgentRun, recovery, restricted bool, resumable func() bool) LifecyclePolicy {
	policy := LifecyclePolicy{Recovery: recovery, Restricted: restricted}
	switch record.Status {
	case "completed", "turn_limit":
		policy.CanContinue = !restricted
	case "cancelled", "interrupted":
		policy.CanContinue = !restricted && !recovery
	case "failed":
		policy.CanContinue = !restricted && !recovery && resumable != nil && resumable()
	case "running", "awaiting_approval":
		policy.CanSteer = !restricted
	case "running_elsewhere":
		policy.CanContinue = !restricted && !recovery
		policy.Resumable = false
	}
	if record.Status != "running_elsewhere" {
		policy.Resumable = policy.CanContinue
	}
	return policy
}

func WakePolicy(record session.AgentRun) string {
	if record.NotifyWhenDone && record.NotifyOrigin != "" {
		return "eager"
	}
	if record.NotifyOrigin != "" {
		return "lifecycle"
	}
	return "none"
}

func ReceiptMetadataMap(record session.AgentRun) map[string]any {
	fields := map[string]any{"wake_policy": WakePolicy(record)}
	if record.ProviderActivity != "" {
		fields["provider_activity"] = record.ProviderActivity
	}
	if record.Label != "" {
		fields["label"] = record.Label
	}
	if record.Handle != "" {
		fields["handle"] = record.Handle
	}
	if record.RunGeneration != 0 {
		fields["run_generation"] = record.RunGeneration
	}
	if record.Model != "" {
		fields["configured_model"] = record.Model
	}
	if record.BaseDir != "" {
		fields["cwd"] = record.BaseDir
	}
	if record.TurnsGranted != 0 {
		fields["turns_granted"] = record.TurnsGranted
	}
	return fields
}

// PermittedNames returns the sorted, deduplicated catalog names accepted by authorize.
func PermittedNames(names []string, authorize func(string) error) []string {
	names = append([]string(nil), names...)
	sort.Strings(names)
	permitted := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		if authorize(name) == nil {
			permitted = append(permitted, name)
		}
	}
	return permitted
}
