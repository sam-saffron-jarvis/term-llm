package ui

import (
	"reflect"
	"testing"
)

func TestComputeLCS(t *testing.T) {
	tests := []struct {
		name     string
		old      []string
		new      []string
		expected []string
	}{
		{
			name:     "identical",
			old:      []string{"a", "b", "c"},
			new:      []string{"a", "b", "c"},
			expected: []string{"a", "b", "c"},
		},
		{
			name:     "empty old",
			old:      []string{},
			new:      []string{"a", "b"},
			expected: nil,
		},
		{
			name:     "empty new",
			old:      []string{"a", "b"},
			new:      []string{},
			expected: nil,
		},
		{
			name:     "no common",
			old:      []string{"a", "b"},
			new:      []string{"c", "d"},
			expected: nil,
		},
		{
			name:     "one line changed in middle",
			old:      []string{"a", "b", "c"},
			new:      []string{"a", "x", "c"},
			expected: []string{"a", "c"},
		},
		{
			name:     "insertion",
			old:      []string{"a", "c"},
			new:      []string{"a", "b", "c"},
			expected: []string{"a", "c"},
		},
		{
			name:     "deletion",
			old:      []string{"a", "b", "c"},
			new:      []string{"a", "c"},
			expected: []string{"a", "c"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := computeLCS(tt.old, tt.new)
			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("computeLCS() = %v, want %v", result, tt.expected)
			}
		})
	}
}
