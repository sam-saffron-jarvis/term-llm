package serve

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/app/uploads"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestGrantUploadedFileReads(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	file, err := uploads.ParseUploadedFilePart("archive.zip", "application/zip", base64.StdEncoding.EncodeToString([]byte("PK\x00\xff")))
	must.NoErr(t, err)
	imagePath, err := uploads.SaveBytes("image.png", []byte("image"))
	must.NoErr(t, err)
	sibling, err := uploads.SaveBytes("other.bin", []byte("other session"))
	must.NoErr(t, err)
	outside := filepath.Join(t.TempDir(), "outside.bin")
	must.NoErr(t, os.WriteFile(outside, []byte("private"), 0600))
	approval := tools.NewApprovalManager(tools.NewToolPermissions())
	rt := &serveRuntime{toolMgr: &tools.ToolManager{ApprovalMgr: approval}}
	rt.grantUploadedFileReads([]core.Message{
		{Role: core.RoleUser, Parts: []core.Part{file, {Type: core.PartImage, ImagePath: imagePath}, {Type: core.PartFile, FilePath: outside}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartFile, FilePath: sibling}}},
	})
	for _, path := range []string{file.FilePath, imagePath} {
		for _, tool := range []string{"read_file", "grep", "glob", "view_image"} {
			outcome, err := approval.CheckPathApproval(tool, path, "", false)
			if err != nil || outcome == tools.Cancel {
				t.Fatalf("%s read %s: %v, %v", tool, path, outcome, err)
			}
		}
	}
	for _, tc := range []struct {
		path  string
		write bool
	}{
		{file.FilePath, true}, {sibling, false}, {outside, false}, {serveUploadsDir(), false},
	} {
		outcome, _ := approval.CheckPathApproval("read_file", tc.path, "", tc.write)
		if outcome != tools.Cancel {
			t.Fatalf("unexpected permission: %+v, %v", tc, outcome)
		}
	}
}
