package llm

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/filemime"
)

func TestEffectiveFileUploadPolicyForProviderConfig_DisablesNativeWithEmptyList(t *testing.T) {
	policy := EffectiveFileUploadPolicyForProviderConfig("openai", config.ProviderConfig{
		Type: config.ProviderTypeOpenAI,
		FileUpload: &config.FileUploadConfig{
			NativeMimeTypes: []string{},
		},
	})

	if policy.AllowsNative("application/pdf", 1024) {
		t.Fatal("empty native_mime_types should disable native file forwarding")
	}
	if !policy.AllowsTextEmbed("text/csv", 1024) {
		t.Fatal("text embed defaults should still apply when only native list is overridden")
	}
}

func TestEffectiveFileUploadPolicyForProviderConfig_CustomOpenAIPolicy(t *testing.T) {
	policy := EffectiveFileUploadPolicyForProviderConfig("openai", config.ProviderConfig{
		Type: config.ProviderTypeOpenAI,
		FileUpload: &config.FileUploadConfig{
			NativeMimeTypes: []string{"application/pdf"},
			MaxNativeBytes:  1234,
		},
	})

	if !policy.AllowsNative("application/pdf", 1234) {
		t.Fatal("custom native_mime_types should opt provider into that MIME type")
	}
	if policy.AllowsNative("application/pdf", 1235) {
		t.Fatal("max_native_bytes should be enforced")
	}
	if policy.AllowsNative("application/zip", 10) {
		t.Fatal("unlisted MIME type should not be native")
	}
}

func TestDefaultOpenAIResponsesFileUploadPolicyAcceptsOnlyExactTokens(t *testing.T) {
	policy := DefaultOpenAIResponsesFileUploadPolicy()
	if len(policy.NativeMimeTypes) == 0 {
		t.Fatal("default native MIME types are empty")
	}
	for _, mediaType := range policy.NativeMimeTypes {
		if strings.Contains(mediaType, "*") {
			t.Errorf("default native MIME type %q is a wildcard; the API only matches exact tokens", mediaType)
		}
		if !slices.Contains(openAIResponsesAcceptedFileMIMETypes, mediaType) {
			t.Errorf("default native MIME type %q is not in the accepted list", mediaType)
		}
	}
	if got := filemime.CanonicalUploadMediaType("common_helper.rb", "text/x-ruby-script"); !policy.AllowsNative(got, 1024) {
		t.Error("default native policy should allow the canonical .rb token")
	}
	if policy.AllowsNative("text/x-ruby-script", 1024) {
		t.Error("default native policy must not allow an unrecognized text label")
	}
}

// TestPortableTextEmbedTypesAreDerivedFromTheTextLikeSet pins the derivation: the
// portable allowlist is exactly the text/* wildcard plus the sorted text-like
// application types, so it can never be narrower than the canonicalizer's idea of
// text (it used to be a hand copy kept in sync by a guard test).
func TestPortableTextEmbedTypesAreDerivedFromTheTextLikeSet(t *testing.T) {
	portable := DefaultPortableTextFileUploadPolicy()
	if len(portable.TextEmbedMimeTypes) == 0 || portable.TextEmbedMimeTypes[0] != "text/*" {
		t.Fatalf("portable text embed types = %v, want text/* first", portable.TextEmbedMimeTypes)
	}
	want := append([]string{"text/*"}, slices.Sorted(maps.Keys(textLikeApplicationMIMETypes))...)
	if !slices.Equal(portable.TextEmbedMimeTypes, want) {
		t.Fatalf("portable text embed types = %v, want %v", portable.TextEmbedMimeTypes, want)
	}
	for mediaType := range textLikeApplicationMIMETypes {
		if !portable.AllowsTextEmbed(mediaType, 1024) {
			t.Errorf("portable policy does not embed %q", mediaType)
		}
	}
}
