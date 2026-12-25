package serve

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/hubhost"
	"github.com/term-llm/term-llm/internal/app/uploads"
	"github.com/term-llm/term-llm/internal/hub"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Real reverse WebSocket Hub -> authenticated node routes -> engine -> scripted
// mock provider. Every original is a complete, decoded noisy PNG, not padding.
func TestSixLargeUploadRefsThroughReverseHub(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("six originals received")
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		rt := &serveRuntime{provider: provider, providerKey: provider.Name(), engine: engine.NewEngine(provider, nil), defaultModel: "mock-model"}
		rt.Touch()
		return rt, nil
	})
	defer manager.Close()
	srv := uploadTestServer()
	srv.sessionMgr = manager
	srv.responseRuns = newServeResponseRunManager()
	defer srv.responseRuns.Close()
	var responseCalls, uploadCalls atomic.Int32
	handler := srv.httpHandler()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/v1/responses" {
			responseCalls.Add(1)
		}
		if r.URL.Path == "/chat/uploads" && r.Method == http.MethodPost {
			uploadCalls.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	defer backend.Close()
	node := hub.Node{ID: "artist", Name: "Artist", Connection: "reverse", BasePath: "/chat", Token: srv.cfg.token}
	hubServer := hubhost.NewServer(hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{node}}), nil, hubhost.HandlerOptions{})
	hubTS := httptest.NewServer(hubServer.Handler())
	defer hubTS.Close()
	// A nonempty Origin without Fetch Metadata exercises configured public Hub
	// origin validation even though the connector replaces backend Host.
	srv.cfg.hubURL = hubTS.URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hubhost.RunReverseConnector(ctx, hubTS.URL, node.ID, node.Token, backend.URL, node.BasePath, backend.Client())
	waitForReverseNode(t, hubServer, node.ID)
	base := hubTS.URL + "/node/artist"
	const count = 6
	originals := make([][]byte, count)
	inline := make([]map[string]any, count)
	refs := make([]map[string]any, count)
	paths := make([]string, count)
	uploadErrs := make([]error, count)
	uploadSem := make(chan struct{}, uploads.MaxConcurrent)
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			raw, err := noisyUploadPNG(i + 1)
			if err != nil {
				uploadErrs[i] = err
				return
			}
			originals[i] = raw
			filename := fmt.Sprintf("original-%d.png", i+1)
			inline[i] = map[string]any{"type": "input_image", "filename": filename, "image_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)}
			uploadSem <- struct{}{}
			r, _ := http.NewRequest(http.MethodPost, base+"/uploads", bytes.NewReader(raw))
			r.Header.Set("Content-Type", "image/png")
			r.Header.Set(uploads.FilenameHeader, url.PathEscape(filename))
			r.Header.Set("Origin", hubTS.URL)
			resp, err := hubTS.Client().Do(r)
			if err != nil {
				<-uploadSem
				uploadErrs[i] = err
				return
			}
			reply, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			<-uploadSem
			if err != nil {
				uploadErrs[i] = err
				return
			}
			if resp.StatusCode != 201 {
				uploadErrs[i] = fmt.Errorf("upload %d status=%d: %s", i+1, resp.StatusCode, reply)
				return
			}
			var ref uploads.Reference
			if err := json.Unmarshal(reply, &ref); err != nil {
				uploadErrs[i] = err
				return
			}
			if ref.SizeBytes != int64(len(raw)) || ref.Filename != filename {
				uploadErrs[i] = fmt.Errorf("ref = %#v", ref)
				return
			}
			refs[i] = map[string]any{"type": "input_upload", "upload_id": ref.UploadID}
			paths[i] = filepath.Join(uploads.Dir(), ref.UploadID)
		}(i)
	}
	wg.Wait()
	for i, err := range uploadErrs {
		must.NoErr(t, err)
		t.Logf("original=original-%d.png bytes=%d upload_status=201", i+1, len(originals[i]))
	}
	makeBody := func(parts []map[string]any) []byte {
		body, err := json.Marshal(map[string]any{"stream": true, "input": []any{map[string]any{"type": "message", "role": "user", "content": parts}}})
		must.NoErr(t, err)
		return body
	}
	inlineBody := makeBody(inline)
	if len(inlineBody) <= hubhost.ReverseMaxRequestBodyBytes {
		t.Fatal("inline control is below transport limit")
	}
	send := func(body []byte, instance string) (int, http.Header, []byte) {
		r, _ := http.NewRequest(http.MethodPost, base+"/v1/responses", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", hubTS.URL)
		r.Header.Set("Idempotency-Key", "six-large-upload-refs")
		r.Header.Set(requestSessionIDHeader, "six-large-uploads")
		if instance != "" {
			r.Header.Set(responseServerInstanceHeader, instance)
		}
		resp, err := hubTS.Client().Do(r)
		must.NoErr(t, err)
		reply, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		must.NoErr(t, err)
		return resp.StatusCode, resp.Header, reply
	}
	status, _, reply := send(inlineBody, "")
	if status != 413 || responseCalls.Load() != 0 || len(provider.RecordedRequests()) != 0 {
		t.Fatalf("legacy control=%d backend=%d provider=%d: %s", status, responseCalls.Load(), len(provider.RecordedRequests()), reply)
	}
	body := makeBody(refs)
	if len(body) > 4096 {
		t.Fatalf("reference body is too large: %d", len(body))
	}
	instance := srv.responseAdmissionInstance()
	status, headers, reply := send(body, instance)
	if status != 200 {
		t.Fatalf("reference response = %d %s", status, reply)
	}
	responseID := headers.Get("X-Response-ID")
	if responseID == "" {
		t.Fatal("missing response ID")
	}
	status, headers, reply = send(body, instance)
	if status != 200 || headers.Get("X-Response-ID") != responseID {
		t.Fatalf("replay = %d %s", status, reply)
	}
	requests := provider.RecordedRequests()
	if len(requests) != 1 || srv.responseRuns.Diagnostics().IdempotencyReplays != 1 || uploadCalls.Load() != 6 {
		t.Fatalf("provider=%d replays=%d uploads=%d", len(requests), srv.responseRuns.Diagnostics().IdempotencyReplays, uploadCalls.Load())
	}
	var images []core.Part
	for _, msg := range requests[0].Messages {
		for _, p := range msg.Parts {
			if p.Type == core.PartImage {
				images = append(images, p)
			}
		}
	}
	if len(images) != 6 {
		t.Fatalf("provider image count=%d", len(images))
	}
	verifyErrs := make([]error, len(images))
	for i, p := range images {
		wg.Add(1)
		go func(i int, p core.Part) {
			defer wg.Done()
			if p.ImagePath != paths[i] {
				verifyErrs[i] = fmt.Errorf("image %d path=%s want=%s", i, p.ImagePath, paths[i])
				return
			}
			raw, err := os.ReadFile(paths[i])
			if err != nil || !bytes.Equal(raw, originals[i]) {
				verifyErrs[i] = fmt.Errorf("original %d changed: %v", i, err)
				return
			}
			sent, err := base64.StdEncoding.DecodeString(p.ImageData.Base64)
			if err != nil || len(sent) >= len(raw) || len(sent) > uploads.MaxLLMImageBytes || p.ImageData.Width != 1400 || p.ImageData.Height != 1400 {
				verifyErrs[i] = fmt.Errorf("image %d model bytes=%d original=%d metadata=%#v error=%v", i, len(sent), len(raw), p.ImageData, err)
				return
			}
			if _, _, err := image.Decode(bytes.NewReader(sent)); err != nil {
				verifyErrs[i] = err
				return
			}
		}(i, p)
	}
	wg.Wait()
	for _, err := range verifyErrs {
		must.NoErr(t, err)
	}
	entries, err := os.ReadDir(uploads.Dir())
	if err != nil || len(entries) != 6 {
		t.Fatalf("originals duplicated: %d, %v", len(entries), err)
	}
	// Even a retry of an accepted send must not reach parsing/provider on a
	// different server incarnation. The response identity remains unchanged.
	status, _, reply = send(body, "srv_different-incarnation")
	if status != 409 || !strings.Contains(string(reply), "server_instance_changed") || len(provider.RecordedRequests()) != 1 {
		t.Fatalf("instance mismatch=%d %s", status, reply)
	}
	t.Logf("inline_control=%d bytes=>413; refs=%d bytes=>200; provider_images=6; replay=200/no new originals", len(inlineBody), len(body))
}

func noisyUploadPNG(seed int) ([]byte, error) {
	im := image.NewNRGBA(image.Rect(0, 0, 1400, 1400))
	rng := rand.New(rand.NewSource(int64(seed)))
	_, _ = rng.Read(im.Pix)
	for j := 3; j < len(im.Pix); j += 4 {
		im.Pix[j] = 255
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, im); err != nil {
		return nil, err
	}
	raw := buf.Bytes()
	decoded, err := png.Decode(bytes.NewReader(raw))
	if err != nil || decoded.Bounds() != im.Bounds() || len(raw) >= uploads.MaxAttachmentBytes || len(raw) <= 5<<20 {
		return nil, fmt.Errorf("fixture dimensions/size/encoding: size=%d err=%v", len(raw), err)
	}
	return raw, nil
}
