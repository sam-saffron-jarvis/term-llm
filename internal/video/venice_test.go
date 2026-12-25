package video

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNewVeniceProviderTrimsAPIKey(t *testing.T) {
	provider := NewVeniceProvider("  test-key\n")
	if provider.apiKey != "test-key" {
		t.Fatalf("apiKey = %q, want %q", provider.apiKey, "test-key")
	}
}

func TestNewVeniceProviderStripsBearerPrefix(t *testing.T) {
	provider := NewVeniceProvider("  Bearer test-key\n")
	if provider.apiKey != "test-key" {
		t.Fatalf("apiKey = %q, want %q", provider.apiKey, "test-key")
	}
}

func TestResolveModel(t *testing.T) {
	if got := ResolveModel("", false); got != veniceDefaultTextModel {
		t.Fatalf("ResolveModel text default = %q, want %q", got, veniceDefaultTextModel)
	}
	if got := ResolveModel("", true); got != veniceDefaultImageModel {
		t.Fatalf("ResolveModel image default = %q, want %q", got, veniceDefaultImageModel)
	}
	if got := ResolveModel("custom-model", true); got != "custom-model" {
		t.Fatalf("ResolveModel explicit = %q, want custom-model", got)
	}
}

func TestValidateEnums(t *testing.T) {
	must.NoErr(t, ValidateDuration("5s"), "ValidateDuration(5s)")
	if err := ValidateDuration("-3s"); err == nil {
		t.Fatal("expected invalid duration error")
	}
	must.NoErr(t, ValidateResolution("720p"), "ValidateResolution(720p)")
	if err := ValidateResolution("bad"); err == nil {
		t.Fatal("expected invalid resolution error")
	}
	must.NoErr(t, ValidateAspectRatio("16:9"), "ValidateAspectRatio(16:9)")
	if err := ValidateAspectRatio("wide"); err == nil {
		t.Fatal("expected invalid aspect ratio error")
	}
}

func TestDataURLSniffsMimeWhenPathHasNoExtension(t *testing.T) {
	url := dataURL("-", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	if !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatalf("dataURL = %q, want image/png prefix", url)
	}
}

func TestVeniceProviderQuoteQueueRetrieve(t *testing.T) {
	var queueSawImageURL bool
	var queueSawReferences bool
	retrieveCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case veniceVideoQuoteEndpoint:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["model"] != "longcat-distilled-image-to-video" {
				t.Fatalf("quote model = %v", body["model"])
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"quote":0.09}`))
		case veniceVideoQueueEndpoint:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if imageURL, ok := body["image_url"].(string); ok && strings.HasPrefix(imageURL, "data:image/png;base64,") {
				queueSawImageURL = true
			}
			if refs, ok := body["reference_image_urls"].([]any); ok && len(refs) == 2 {
				first, firstOK := refs[0].(string)
				second, secondOK := refs[1].(string)
				queueSawReferences = firstOK && secondOK && strings.HasPrefix(first, "data:image/png;base64,") && strings.HasPrefix(second, "data:image/jpeg;base64,")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"venice-video-model","queue_id":"queue-123"}`))
		case veniceVideoRetrieveEndpoint:
			retrieveCalls++
			if retrieveCalls == 1 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"PROCESSING","average_execution_time":120000,"execution_duration":15000}`))
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("fake-mp4-data"))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	provider := NewVeniceProvider("test-key")
	provider.baseURL = server.URL
	provider.client = server.Client()

	quote, err := provider.Quote(context.Background(), Request{
		Model:       veniceDefaultImageModel,
		Duration:    "5s",
		AspectRatio: "16:9",
		Resolution:  ptr("720p"),
	})
	must.NoErr(t, err, "Quote error")
	if quote.Amount != 0.09 {
		t.Fatalf("quote = %v, want 0.09", quote.Amount)
	}

	job, err := provider.Queue(context.Background(), Request{
		Model:       veniceDefaultImageModel,
		Prompt:      "romeo being adorable",
		Duration:    "5s",
		AspectRatio: "16:9",
		Resolution:  ptr("720p"),
		ImagePath:   "romeo.png",
		ImageData:   []byte{0x89, 'P', 'N', 'G'},
		ReferenceImages: []InputImage{
			{Path: "romeo-1.png", Data: []byte{0x89, 'P', 'N', 'G'}},
			{Path: "romeo-2.jpg", Data: []byte{0xff, 0xd8, 0xff, 0xdb}},
		},
	})
	must.NoErr(t, err, "Queue error")
	if job.QueueID != "queue-123" || job.Model != "venice-video-model" {
		t.Fatalf("job = %+v", job)
	}
	if !queueSawImageURL {
		t.Fatal("expected queue request to include data URL image")
	}
	if !queueSawReferences {
		t.Fatal("expected queue request to include reference_image_urls")
	}

	var data bytes.Buffer
	processing, err := provider.RetrieveTo(context.Background(), *job, &data, false)
	must.NoErr(t, err, "Retrieve processing error")
	if processing.Done || processing.Status != "PROCESSING" || data.Len() != 0 {
		t.Fatalf("processing response = %+v, data = %q", processing, data.String())
	}

	complete, err := provider.RetrieveTo(context.Background(), *job, &data, false)
	must.NoErr(t, err, "Retrieve complete error")
	if !complete.Done {
		t.Fatal("expected completed retrieval")
	}
	if complete.MimeType != "video/mp4" {
		t.Fatalf("MimeType = %q, want video/mp4", complete.MimeType)
	}
	if data.String() != "fake-mp4-data" {
		t.Fatalf("unexpected data %q", data.String())
	}
}

func ptr[T any](v T) *T { return &v }
