package servehttp

import (
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNormalizeBasePath(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "already normalized", raw: "/chat", want: "/chat"},
		{name: "trims spaces", raw: "  /chat  ", want: "/chat"},
		{name: "adds slash", raw: "chat", want: "/chat"},
		{name: "multi segment", raw: "/a/b", want: "/a/b"},
		{name: "trims trailing", raw: "/chat/", want: "/chat"},
		{name: "trims multiple trailing", raw: "/chat//", want: "/chat"},
		{name: "empty", raw: "  ", wantErr: true},
		{name: "root", raw: "/", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeBasePath(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			must.NoErr(t, err, "NormalizeBasePath")
			if got != tt.want {
				t.Fatalf("NormalizeBasePath() = %q, want %q", got, tt.want)
			}
		})
	}
}
