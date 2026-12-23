package core

import (
	"reflect"
	"slices"
	"testing"
)

func TestInsertRequestContextPreservesUserTurnAnchor(t *testing.T) {
	original := []Message{SystemText("system"), DeveloperText("leading instructions"), UserText("first"), RequestOnlyText(RoleUser, "go on"), AssistantText("reply"), UserText("second")}
	for _, test := range []struct{ turn, index int }{{0, -1}, {1, 2}, {2, 5}, {3, -1}} {
		input := make([]Message, len(original), len(original)+2)
		copy(input, original)
		got, want := InsertRequestContext(input, "skill instructions", test.turn), original
		if test.index >= 0 {
			want = slices.Insert(slices.Clone(original), test.index, RequestOnlyText(RoleDeveloper, "skill instructions"))
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("turn %d: got %q, want %q", test.turn, outline(got), outline(want))
		}
		if !reflect.DeepEqual(input[:len(original)], original) || input[:cap(input)][len(original)].Role != "" {
			t.Fatalf("turn %d: context insertion mutated the caller's history", test.turn)
		}
	}
}
