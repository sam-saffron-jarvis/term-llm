package image

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/mediautil"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

const (
	openaiMinPixels   = 655_360
	openaiMaxPixels   = 8_294_400
	openaiMaxEdge     = 3_840
	openaiSizeStep    = 16
	openai1KPixels    = 1_024 * 1_024
	openai2KPixels    = 2_048 * 2_048
	openaiSquare1K    = "1024x1024"
	openaiQualityAuto = "auto"
	openaiFormatPNG   = "png"
)

var (
	openaiDefaultModel = config.DefaultImageOpenAIModel
	openaiHTTPClient   = &http.Client{}
)

// OpenAIProvider implements ImageProvider using OpenAI's Image API.
//
// GPT Image 2 supports both /v1/images/generations and /v1/images/edits, accepts
// multiple reference images on edits, and allows flexible resolutions as long as
// they satisfy OpenAI's documented constraints (multiples of 16, max 3840px edge,
// max 3:1 aspect ratio, pixel count between 655,360 and 8,294,400).
// Older GPT Image models keep the legacy 3-size behavior.
type OpenAIProvider struct {
	apiKey   string
	model    string
	endpoint openaiapi.Endpoint
}

// NewOpenAIProviderWithEndpoint uses an already-resolved endpoint.
func NewOpenAIProviderWithEndpoint(apiKey, model string, endpoint openaiapi.Endpoint) *OpenAIProvider {
	if model == "" {
		model = openaiDefaultModel
	}
	return &OpenAIProvider{apiKey: apiKey, model: model, endpoint: endpoint}
}

func (p *OpenAIProvider) Name() string {
	return "OpenAI"
}

func (p *OpenAIProvider) SupportsEdit() bool {
	return true
}

func (p *OpenAIProvider) SupportsMultiImage() bool {
	return true
}

func (p *OpenAIProvider) Generate(ctx context.Context, req GenerateRequest) (*ImageResult, error) {
	ctx, cancel := mediautil.WithMediaTimeout(ctx)
	defer cancel()
	genReq := openaiGenerateRequest{
		Model:        p.model,
		Prompt:       req.Prompt,
		Size:         openaiSizeFromRequest(p.model, req.Size, req.AspectRatio),
		Quality:      imageOption(req.Quality, openaiQualityAuto),
		Background:   req.Background,
		OutputFormat: openaiFormatPNG,
		N:            1,
	}

	if req.GIF != nil {
		if err := req.validateGIF(gifFrameLimit("openai", p.model, strings.TrimSuffix(p.endpoint.URL(""), "/"))); err != nil {
			return nil, err
		}
		genReq.OutputFormat, genReq.GIFOptions = "gif", req.GIF
		genReq.Size = "auto"
	}
	jsonBody, err := json.Marshal(genReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.endpoint.URL("images/generations"), bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)

	result, err := p.doRequest(httpReq)
	return generationResult(req.GIF, result, err)
}

func (p *OpenAIProvider) Edit(ctx context.Context, req EditRequest) (*ImageResult, error) {
	ctx, cancel := mediautil.WithMediaTimeout(ctx)
	defer cancel()
	if len(req.InputImages) == 0 {
		return nil, fmt.Errorf("no input image provided")
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	for _, inputImg := range req.InputImages {
		mimeType := getMimeType(inputImg.Path)
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image[]"; filename="%s"`, filepath.Base(inputImg.Path)))
		h.Set("Content-Type", mimeType)
		part, err := writer.CreatePart(h)
		if err != nil {
			return nil, fmt.Errorf("failed to create form file: %w", err)
		}
		if _, err := part.Write(inputImg.Data); err != nil {
			return nil, fmt.Errorf("failed to write image data: %w", err)
		}
	}

	fields := map[string]string{
		"model":         p.model,
		"prompt":        req.Prompt,
		"size":          openaiSizeFromRequest(p.model, req.Size, req.AspectRatio),
		"quality":       imageOption(req.Quality, openaiQualityAuto),
		"background":    req.Background,
		"output_format": openaiFormatPNG,
		"n":             "1",
	}
	for key, value := range fields {
		if value == "" {
			continue
		}
		if err := writer.WriteField(key, value); err != nil {
			return nil, fmt.Errorf("failed to write form field %q: %w", key, err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.endpoint.URL("images/edits"), &body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", writer.FormDataContentType())
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)

	return p.doRequest(httpReq)
}

func (p *OpenAIProvider) doRequest(httpReq *http.Request) (*ImageResult, error) {
	root := strings.TrimSuffix(p.endpoint.URL(""), "/")
	return doOpenAIImageRequest(providerhttp.WithHeaders(openaiHTTPClient, root, false, p.endpoint.Headers), httpReq)
}

func doOpenAIImageRequest(client *http.Client, httpReq *http.Request) (*ImageResult, error) {
	resp, err := proxyclient.Do(client, httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, providerhttp.NewStatusError("", resp, body)
	}

	var apiResp openaiResponse
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	if apiResp.Error != nil {
		return nil, fmt.Errorf("API error: %s", apiResp.Error.Message)
	}

	if len(apiResp.Data) == 0 {
		return nil, fmt.Errorf("no image data in response")
	}

	if apiResp.Data[0].B64JSON != "" {
		imageData, err := base64.StdEncoding.DecodeString(apiResp.Data[0].B64JSON)
		if err != nil {
			return nil, fmt.Errorf("failed to decode image: %w", err)
		}
		return &ImageResult{
			Data:     imageData,
			MimeType: "image/png",
		}, nil
	}

	if apiResp.Data[0].URL != "" {
		fetchReq, err := http.NewRequestWithContext(httpReq.Context(), "GET", apiResp.Data[0].URL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create image URL request: %w", err)
		}
		resp, err := client.Do(fetchReq)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch image URL: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			return nil, providerhttp.NewStatusErrorMessagef(resp, body, "image URL returned status %d: %s", resp.StatusCode, string(body))
		}
		imageData, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read image from URL: %w", err)
		}
		return &ImageResult{
			Data:     imageData,
			MimeType: "image/png",
		}, nil
	}

	return nil, fmt.Errorf("no image data in response (neither b64_json nor url)")
}

// OpenAI API types
type openaiGenerateRequest struct {
	*GIFOptions
	Model        string `json:"model"`
	Prompt       string `json:"prompt"`
	Size         string `json:"size"`
	Quality      string `json:"quality"`
	Background   string `json:"background,omitempty"`
	OutputFormat string `json:"output_format"`
	N            int    `json:"n"`
}

type openaiResponse struct {
	Data  []openaiImageData `json:"data"`
	Error *openaiError      `json:"error,omitempty"`
}

type openaiImageData struct {
	B64JSON string `json:"b64_json,omitempty"`
	URL     string `json:"url,omitempty"`
}

type openaiError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

func imageOption(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}

func openaiSizeFromRequest(model, size, aspectRatio string) string {
	if strings.HasPrefix(model, "gpt-image-2") {
		return openaiFlexibleSize(size, aspectRatio)
	}
	return openaiLegacySizeFromAspectRatio(aspectRatio)
}

// openaiLegacySizeFromAspectRatio maps a normalized aspect ratio to the legacy
// GPT Image size set used by earlier OpenAI image models.
func openaiLegacySizeFromAspectRatio(ar string) string {
	switch ar {
	case "16:9", "3:2", "4:3":
		return "1536x1024"
	case "9:16", "2:3", "3:4":
		return "1024x1536"
	default:
		return openaiSquare1K
	}
}

// openaiFlexibleSize maps the normalized term-llm size/aspect-ratio inputs onto
// a valid GPT Image 2 resolution. OpenAI documents these constraints for
// gpt-image-2: max edge 3840px, both edges multiples of 16, long/short ratio at
// most 3:1, and total pixels between 655,360 and 8,294,400.
func openaiFlexibleSize(size, aspectRatio string) string {
	wRatio, hRatio := openaiAspectRatioComponents(aspectRatio)
	targetPixels := openaiTargetPixels(size)
	if width, height, ok := openaiExactFlexibleSize(targetPixels, wRatio, hRatio); ok {
		return fmt.Sprintf("%dx%d", width, height)
	}
	if width, height := openaiApproxFlexibleSize(targetPixels, wRatio, hRatio); openaiValidSize(width, height) {
		return fmt.Sprintf("%dx%d", width, height)
	}
	return openaiSquare1K
}

func openaiExactFlexibleSize(targetPixels, wRatio, hRatio int) (int, int, bool) {
	// wRatio and hRatio are coprime, so at least one is odd and both edges are
	// multiples of openaiSizeStep iff scale is a multiple of openaiSizeStep.
	maxScale := openaiMaxEdge / max(wRatio, hRatio)
	bestW, bestH := 0, 0
	for scale := openaiSizeStep; scale <= maxScale; scale += openaiSizeStep {
		w, h := wRatio*scale, hRatio*scale
		pixels := w * h
		if pixels > openaiMaxPixels {
			break
		}
		if pixels < openaiMinPixels {
			continue
		}
		if pixels <= targetPixels || bestW == 0 {
			bestW, bestH = w, h
		}
		if pixels >= targetPixels {
			break
		}
	}
	return bestW, bestH, bestW > 0
}

func openaiApproxFlexibleSize(targetPixels, wRatio, hRatio int) (int, int) {
	aspect := float64(wRatio) / float64(hRatio)
	idealW := math.Sqrt(float64(targetPixels) * aspect)
	idealH := math.Sqrt(float64(targetPixels) / aspect)
	if idealW > openaiMaxEdge {
		idealW, idealH = openaiMaxEdge, openaiMaxEdge/aspect
	} else if idealH > openaiMaxEdge {
		idealW, idealH = openaiMaxEdge*aspect, openaiMaxEdge
	}

	clampStep := func(v float64) int {
		return max(openaiSizeStep, min(openaiMaxEdge, int(v)*openaiSizeStep))
	}
	ws := [2]int{clampStep(math.Floor(idealW / openaiSizeStep)), clampStep(math.Ceil(idealW / openaiSizeStep))}
	hs := [2]int{clampStep(math.Floor(idealH / openaiSizeStep)), clampStep(math.Ceil(idealH / openaiSizeStep))}
	bestW, bestH := 0, 0
	bestAspectErr := math.Inf(1)
	bestPixelDiff := math.MaxInt
	for _, w := range ws {
		for _, h := range hs {
			if !openaiValidSize(w, h) {
				continue
			}
			aspectErr := math.Abs(math.Log((float64(w) / float64(h)) / aspect))
			pixelDiff := w*h - targetPixels
			if pixelDiff < 0 {
				pixelDiff = -pixelDiff
			}
			if bestW == 0 || aspectErr < bestAspectErr-1e-12 || (math.Abs(aspectErr-bestAspectErr) <= 1e-12 && pixelDiff < bestPixelDiff) {
				bestW, bestH, bestAspectErr, bestPixelDiff = w, h, aspectErr, pixelDiff
			}
		}
	}
	return bestW, bestH
}

func openaiValidSize(w, h int) bool {
	if w <= 0 || h <= 0 || w > openaiMaxEdge || h > openaiMaxEdge || w%openaiSizeStep != 0 || h%openaiSizeStep != 0 {
		return false
	}
	pixels := w * h
	return pixels >= openaiMinPixels && pixels <= openaiMaxPixels && max(w, h) <= 3*min(w, h)
}

func openaiTargetPixels(size string) int {
	switch strings.ToUpper(strings.TrimSpace(size)) {
	case "4K":
		return openaiMaxPixels
	case "2K":
		return openai2KPixels
	default:
		return openai1KPixels
	}
}

func openaiAspectRatioComponents(ar string) (int, int) {
	parts := strings.SplitN(strings.TrimSpace(ar), ":", 2)
	if len(parts) != 2 {
		return 1, 1
	}
	w, err := strconv.Atoi(parts[0])
	if err != nil || w <= 0 {
		return 1, 1
	}
	h, err := strconv.Atoi(parts[1])
	if err != nil || h <= 0 {
		return 1, 1
	}
	hi, lo := max(w, h), min(w, h)
	if hi/3 > lo || (hi/3 == lo && hi%3 != 0) {
		return 1, 1
	}
	divisor := gcd(w, h)
	return w / divisor, h / divisor
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	if a < 0 {
		return -a
	}
	if a == 0 {
		return 1
	}
	return a
}
