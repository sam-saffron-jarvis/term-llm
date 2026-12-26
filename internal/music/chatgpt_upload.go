package music

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	soundFileUseCase           = "codex"
	soundBlobUploadMaxAttempts = 3
	soundFinalizeTimeout       = 30 * time.Second
	soundFinalizeRetryDelay    = 250 * time.Millisecond
)

type uploadedSoundFile struct {
	FileID      string
	DownloadURL string
}

type createSoundFileResponse struct {
	FileID             string            `json:"file_id"`
	UploadURL          string            `json:"upload_url"`
	UploadHeaders      map[string]string `json:"upload_headers"`
	PDFC2PAReservation bool              `json:"pdf_c2pa_reservation"`
}

type finalizeSoundFileResponse struct {
	Status       string `json:"status"`
	DownloadURL  string `json:"download_url"`
	ErrorMessage string `json:"error_message"`
}

// uploadContinuationFile uploads a private .dat continuation file via the
// ChatGPT backend /files three-step protocol used by Codex MCP file params.
// Direct mode only: callers must fail closed before reaching this in proxy mode.
func (p *ChatGPTProvider) uploadContinuationFile(ctx context.Context, path string, debug bool) (*uploadedSoundFile, error) {
	if p.delegated {
		return nil, fmt.Errorf("--extend requires direct ChatGPT login; managed proxy mode does not support file uploads")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read --extend continuation file: %w", err)
	}
	if len(data) == 0 || int64(len(data)) > chatGPTSoundMaxContBytes {
		return nil, fmt.Errorf("--extend continuation file size is out of bounds")
	}
	createReq := map[string]any{
		"file_name": filepath.Base(path),
		"file_size": len(data),
		"use_case":  soundFileUseCase,
	}
	createBody, err := json.Marshal(createReq)
	if err != nil {
		return nil, fmt.Errorf("encode continuation upload request: %w", err)
	}
	if debug {
		debugLog("ChatGPT Sound Upload", "POST %s/files size=%d", p.baseURL, len(data))
	}
	respBody, _, err := p.doAuthenticatedJSON(ctx, p.baseURL+"/files", createBody, "application/json", debug, "ChatGPT Sound Upload Create Response")
	if err != nil {
		return nil, fmt.Errorf("create continuation upload: %w", err)
	}
	var created createSoundFileResponse
	if err := json.Unmarshal(respBody, &created); err != nil || strings.TrimSpace(created.FileID) == "" || strings.TrimSpace(created.UploadURL) == "" {
		return nil, fmt.Errorf("invalid continuation upload response")
	}
	if err := p.putContinuationBlob(ctx, created.UploadURL, created.UploadHeaders, data, debug); err != nil {
		return nil, err
	}
	downloadURL, err := p.finalizeContinuationUpload(ctx, created.FileID, created.PDFC2PAReservation, createReq, debug)
	if err != nil {
		return nil, err
	}
	return &uploadedSoundFile{FileID: created.FileID, DownloadURL: downloadURL}, nil
}

func (p *ChatGPTProvider) putContinuationBlob(ctx context.Context, uploadURL string, extraHeaders map[string]string, data []byte, debug bool) error {
	u, err := url.Parse(uploadURL)
	if err != nil {
		return fmt.Errorf("invalid continuation upload URL")
	}
	validate := p.validateSignedURLFn
	if validate == nil {
		validate = validateSoundSignedURL
	}
	if err := validate(u); err != nil {
		return fmt.Errorf("continuation blob upload blocked: %w", err)
	}
	for attempt := 1; attempt <= soundBlobUploadMaxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("build continuation blob upload request")
		}
		req.ContentLength = int64(len(data))
		req.Header.Set("x-ms-blob-type", "BlockBlob")
		req.Header.Set("Content-Length", strconv.Itoa(len(data)))
		for k, v := range extraHeaders {
			if isDisallowedBlobHeader(k) {
				continue
			}
			req.Header.Set(k, v)
		}
		resp, err := p.downloadClient.Do(req)
		if err != nil {
			if attempt < soundBlobUploadMaxAttempts && ctx.Err() == nil {
				if waitErr := waitContext(ctx, time.Duration(attempt)*250*time.Millisecond); waitErr != nil {
					return waitErr
				}
				continue
			}
			return sanitizeTransportError("continuation blob upload", err)
		}
		_, _ = readBoundedBody(resp.Body, 4096)
		_ = resp.Body.Close()
		if debug {
			debugLog("ChatGPT Sound Blob Upload", "attempt=%d status=%d", attempt, resp.StatusCode)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return fmt.Errorf("continuation blob upload refused unexpected redirect (HTTP %d)", resp.StatusCode)
		}
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt < soundBlobUploadMaxAttempts {
			if waitErr := waitContext(ctx, time.Duration(attempt)*250*time.Millisecond); waitErr != nil {
				return waitErr
			}
			continue
		}
		return fmt.Errorf("continuation blob upload failed (HTTP %d)", resp.StatusCode)
	}
	return fmt.Errorf("continuation blob upload failed")
}

func isDisallowedBlobHeader(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "authorization", "cookie", "host", "chatgpt-account-id", "content-length":
		return true
	}
	return false
}

func (p *ChatGPTProvider) finalizeContinuationUpload(ctx context.Context, fileID string, pdfC2PA bool, createReq map[string]any, debug bool) (string, error) {
	finalizeURL := p.baseURL + "/files/" + url.PathEscape(fileID) + "/uploaded"
	bodyMap := map[string]any{}
	if pdfC2PA {
		bodyMap["pdf_c2pa_create_request"] = createReq
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return "", fmt.Errorf("encode continuation finalize request: %w", err)
	}
	deadline := time.Now().Add(soundFinalizeTimeout)
	for {
		respBody, _, err := p.doAuthenticatedJSON(ctx, finalizeURL, payload, "application/json", debug, "ChatGPT Sound Upload Finalize Response")
		if err != nil {
			return "", fmt.Errorf("finalize continuation upload: %w", err)
		}
		var finalized finalizeSoundFileResponse
		if err := json.Unmarshal(respBody, &finalized); err != nil {
			return "", fmt.Errorf("invalid continuation finalize response")
		}
		switch finalized.Status {
		case "success":
			if strings.TrimSpace(finalized.DownloadURL) == "" {
				return "", fmt.Errorf("continuation upload missing download URL")
			}
			return finalized.DownloadURL, nil
		case "retry":
			if time.Now().After(deadline) {
				return "", fmt.Errorf("timed out waiting for continuation upload to finalize")
			}
			if err := waitContext(ctx, soundFinalizeRetryDelay); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("continuation upload failed to finalize")
		}
	}
}
