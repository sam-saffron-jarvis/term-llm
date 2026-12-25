package voicehandover

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func testWAV(amplitude float64, durationMS int) []byte {
	const sampleRate = 24000
	samples := sampleRate * durationMS / 1000
	dataLen := samples * 2
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataLen))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataLen))
	for i := 0; i < samples; i++ {
		s := int16(amplitude * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)) * 32767)
		_ = binary.Write(&buf, binary.LittleEndian, s)
	}
	return buf.Bytes()
}

func TestStorePutTakeScopeBindingAndExpiry(t *testing.T) {
	now := time.Now()
	store := NewStore()
	store.now = func() time.Time { return now }
	store.ttl = 30 * time.Second

	speech := testWAV(0.25, 300)
	silent := testWAV(0, 300)

	if _, _, err := store.Put(context.Background(), PutInput{
		Scope: "s1", ClientMessageID: "m1", Purpose: PurposeResponse, MediaType: "audio/wav", Raw: silent,
	}); !errors.Is(err, ErrSilentAudio) {
		t.Fatalf("silent Put err = %v, want ErrSilentAudio", err)
	}

	id, clip, err := store.Put(context.Background(), PutInput{
		Scope: "draft_1", ClientMessageID: "m1", Purpose: PurposeResponse, MediaType: "audio/wav", Raw: speech,
	})
	must.NoErr(t, err)
	if len(clip.WAV) == 0 || clip.DurationMS < 250 {
		t.Fatalf("unexpected clip: len=%d dur=%d", len(clip.WAV), clip.DurationMS)
	}

	// Wrong scope must fail AND delete the entry so probing cannot succeed.
	if _, ok := store.Take(id, "other-scope", "m1", PurposeResponse); ok {
		t.Fatal("Take succeeded with wrong scope")
	}
	if _, ok := store.Take(id, "draft_1", "m1", PurposeResponse); ok {
		t.Fatal("Take succeeded after mismatch deletion")
	}

	// Valid single-use consumption.
	id2, _, err := store.Put(context.Background(), PutInput{
		Scope: "s1", ClientMessageID: "m2", Purpose: PurposeSteer, MediaType: "audio/wav", Raw: speech,
	})
	must.NoErr(t, err)
	if _, ok := store.Take(id2, "s1", "m2", PurposeSteer); !ok {
		t.Fatal("expected valid Take to succeed")
	}
	if _, ok := store.Take(id2, "s1", "m2", PurposeSteer); ok {
		t.Fatal("second Take must fail (single-use)")
	}

	// TTL expiry.
	id3, _, err := store.Put(context.Background(), PutInput{
		Scope: "s1", ClientMessageID: "m3", Purpose: PurposeResponse, MediaType: "audio/wav", Raw: speech,
	})
	must.NoErr(t, err)
	now = now.Add(31 * time.Second)
	if _, ok := store.Take(id3, "s1", "m3", PurposeResponse); ok {
		t.Fatal("expired clip was returned")
	}
}

func TestAbandonedClipReleasedWithoutAnotherRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := NewStore()
		_, _, err := store.Put(t.Context(), PutInput{Scope: "s1", ClientMessageID: "m", Purpose: PurposeResponse, MediaType: "audio/wav", Raw: testWAV(.25, 300)})
		must.NoErr(t, err)
		time.Sleep(EntryTTL + time.Second)
		synctest.Wait()
		if len(store.entries) != 0 || store.totalBytes != 0 {
			t.Fatal("abandoned speech retained in idle store")
		}
	})
}

func TestLiveHandoverExpiryAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tracker LiveTracker
		tracker.SetEnabled(true)
		requests := make(chan string, 1)
		received := make(chan bool, 1)
		publish := func(payload map[string]any) bool { requests <- payload["request_id"].(string); return true }
		go func() { _, ok := tracker.Request(t.Context(), "s", "d", publish); received <- ok }()
		id := <-requests
		if tracker.beginUpload("d", id, "other") != http.StatusConflict {
			t.Fatal("accepted wrong session")
		}
		time.Sleep(time.Second)
		if tracker.beginUpload("d", id, "s") != http.StatusOK {
			t.Fatal("on-time upload rejected")
		}
		time.Sleep(time.Second)
		status, _, _ := tracker.Complete("d", id, "s", &Clip{WAV: []byte("wav")})
		if status != http.StatusOK || !<-received {
			t.Fatal("in-flight upload lost at start deadline")
		}
		time.Sleep(EntryTTL + time.Millisecond)
		synctest.Wait()
		if tracker.entries[0].clip.WAV != nil {
			t.Fatal("abandoned retry retained audio")
		}
		if _, ok := tracker.Request(t.Context(), "s", "expired", publish); ok || tracker.FallbackReason("expired") != "timeout" {
			t.Fatal("timeout did not fall back to text")
		}
		if _, ok := tracker.Request(t.Context(), "s", "term-llm-typed-1", func(map[string]any) bool { t.Fatal("requested typed audio"); return false }); ok || tracker.FallbackReason("term-llm-typed-1") != "typed" {
			t.Fatal("typed should have no clip")
		}
	})
}
