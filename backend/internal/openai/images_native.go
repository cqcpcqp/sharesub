package openai

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

// The Responses tool binds its own image model. Send 2.5 and 2.6 to
// Codex Images directly so the requested variant reaches the upstream.
func usesNativeImages(model string) bool {
	model = strings.ToLower(model)
	switch model {
	case "gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
		"gpt-image-2.5-flare-2026-09-08", "gpt-image-2.5-sunburst-2026-09-08":
		return true
	}
	return model == "gpt-image-2.6" || strings.HasPrefix(model, "gpt-image-2.6-")
}

func buildNativeImagesRequest(request ImagesRequest) ([]byte, error) {
	payload := request.imageOptions()
	payload["prompt"] = request.Prompt
	if request.Stream {
		payload["stream"] = true
	}
	if request.InputFidelity != "" {
		payload["input_fidelity"] = request.InputFidelity
	}
	if request.FrameCount != nil {
		payload["frame_count"] = *request.FrameCount
	}
	if request.FrameDurationMS != nil {
		payload["frame_duration_ms"] = *request.FrameDurationMS
	}
	if request.SVG != nil {
		payload["svg"] = request.SVG
	}
	if len(request.InputImages) > 0 {
		images := make([]map[string]string, 0, len(request.InputImages))
		for _, url := range request.InputImages {
			images = append(images, map[string]string{"image_url": url})
		}
		payload["images"] = images
	}
	if request.MaskImage != "" {
		payload["mask"] = map[string]string{"image_url": request.MaskImage}
	}
	if request.MarkupImage != "" {
		payload["markup"] = map[string]string{"image_url": request.MarkupImage}
	}
	return json.Marshal(payload)
}

type nativeImageData struct {
	B64JSON       string `json:"b64_json"`
	RevisedPrompt string `json:"revised_prompt"`
}

type nativeImageDetails struct {
	Size         string          `json:"size"`
	Quality      string          `json:"quality"`
	Background   string          `json:"background"`
	OutputFormat string          `json:"output_format"`
	Usage        json.RawMessage `json:"usage"`
	Error        *responseError  `json:"error"`
}

func (d nativeImageDetails) addFields(payload map[string]any, model string) {
	payload["model"] = model
	for k, v := range map[string]string{"size": d.Size, "quality": d.Quality, "background": d.Background, "output_format": d.OutputFormat} {
		if v != "" {
			payload[k] = v
		}
	}
	if len(d.Usage) > 0 {
		payload["usage"] = d.Usage
	}
}

func (d nativeImageDetails) readUsage(terminal *terminalResponse) error {
	if len(d.Usage) == 0 {
		return nil
	}
	var usage responseUsage
	if err := json.Unmarshal(d.Usage, &usage); err != nil {
		return err
	}
	// The native Images endpoint only generates image tokens.
	usage.OutputTokenDetails.ImageTokens = usage.OutputTokens
	terminal.Usage = usage
	return nil
}

func (d nativeImageData) payload(format, responseFormat string) map[string]any {
	return imageResultPayload(imagesResult{Result: d.B64JSON, RevisedPrompt: d.RevisedPrompt, OutputFormat: format}, responseFormat)
}

// Codex Images has two wire formats. A streaming client can also receive
// application/json from Codex, in which case emit one completed event per image.
func copyNativeImagesResponse(dst http.ResponseWriter, src *http.Response, startedAt time.Time, request ImagesRequest) (ProxyMetrics, error) {
	mediaType, _, _ := mime.ParseMediaType(src.Header.Get("Content-Type"))
	if request.Stream && mediaType == "text/event-stream" {
		return copyNativeImagesStream(dst, src, startedAt, request)
	}
	var result struct {
		nativeImageDetails
		Created int64             `json:"created"`
		Data    []nativeImageData `json:"data"`
	}
	terminal := terminalResponse{Model: request.Model}
	body, err := io.ReadAll(io.LimitReader(src.Body, maxBufferedResponseBytes+1))
	now := time.Now()
	switch {
	case err != nil || len(body) > maxBufferedResponseBytes:
		terminal.Error = &responseError{Code: "upstream_read_error", Message: "Could not read Images response within the size limit"}
	case mediaType != "application/json" || json.Unmarshal(body, &result) != nil || result.readUsage(&terminal) != nil:
		terminal.Error = &responseError{Code: "invalid_image_response", Message: "Invalid Images JSON response"}
	case result.Error != nil:
		terminal.Error = result.Error
	case len(result.Data) == 0:
		terminal.Error = &responseError{Code: "no_image_output", Message: "Upstream completed without image output"}
	default:
		for _, item := range result.Data {
			if strings.TrimSpace(item.B64JSON) == "" {
				terminal.Error = &responseError{Code: "no_image_output", Message: "Upstream returned an empty image"}
				break
			}
		}
	}
	if terminal.Error != nil {
		return finishImagesFailure(dst, src, request, startedAt, now, time.Time{}, terminal, false, nil)
	}
	copyResponseHeaders(dst.Header(), src.Header)
	if request.Stream {
		dst.Header().Set("Content-Type", "text/event-stream")
		dst.WriteHeader(src.StatusCode)
		for index, item := range result.Data {
			payload := item.payload(result.OutputFormat, request.ResponseFormat)
			result.addFields(payload, request.Model)
			payload["created_at"] = result.Created
			if index < len(result.Data)-1 {
				delete(payload, "usage")
			}
			if err = writeImagesStreamEvent(dst, request, "completed", payload); err != nil {
				break
			}
			if flusher, ok := dst.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	} else {
		data := make([]map[string]any, 0, len(result.Data))
		for _, item := range result.Data {
			data = append(data, item.payload(result.OutputFormat, request.ResponseFormat))
		}
		response := map[string]any{"created": result.Created, "data": data}
		result.addFields(response, request.Model)
		dst.Header().Set("Content-Type", "application/json")
		dst.WriteHeader(src.StatusCode)
		err = json.NewEncoder(dst).Encode(response)
	}
	metrics := proxyMetrics(startedAt, now, now, terminal, err != nil)
	metrics.ImageCount = int64(len(result.Data))
	metrics.ImageSize = result.Size
	return metrics, nil
}

type nativeImageEvent struct {
	nativeImageDetails
	nativeImageData
	Type              string `json:"type"`
	CreatedAt         int64  `json:"created_at"`
	PartialImageIndex int64  `json:"partial_image_index"`
}

func copyNativeImagesStream(dst http.ResponseWriter, src *http.Response, startedAt time.Time, request ImagesRequest) (ProxyMetrics, error) {
	reader := bufio.NewReader(src.Body)
	terminal := terminalResponse{Model: request.Model}
	var firstByte, firstOutput time.Time
	var size string
	disconnected := false
	// Completed events can repeat. Track fingerprints, not the image bodies.
	completed := make(map[[sha256.Size]byte]bool)
	for {
		line, err := readLimitedLine(reader)
		if len(line) > 0 && firstByte.IsZero() {
			firstByte = time.Now()
		}
		if payload, ok := ssePayload(line); ok {
			if bytes.Equal(payload, []byte("[DONE]")) {
				break
			}
			var event nativeImageEvent
			if json.Unmarshal(payload, &event) != nil || event.readUsage(&terminal) != nil {
				terminal.Error = &responseError{Code: "invalid_image_response", Message: "Invalid Images stream event"}
				break
			}
			if event.Error != nil {
				terminal.Error = event.Error
				break
			}
			var suffix string
			switch event.Type {
			case "image_generation.partial_image", "image_edit.partial_image":
				suffix = "partial_image"
			case "image_generation.completed", "image_edit.completed":
				suffix = "completed"
			default:
				terminal.Error = &responseError{Code: "invalid_image_response", Message: "Unexpected Images stream event"}
			}
			if terminal.Error != nil {
				break
			}
			if strings.TrimSpace(event.B64JSON) == "" {
				terminal.Error = &responseError{Code: "no_image_output", Message: "Upstream returned an empty image"}
				break
			}
			if suffix == "completed" {
				id := sha256.Sum256([]byte(event.B64JSON))
				if completed[id] {
					continue
				}
				completed[id] = true
				if len(completed) == 1 {
					size = event.Size
				}
			}
			if firstOutput.IsZero() {
				firstOutput = time.Now()
				copyResponseHeaders(dst.Header(), src.Header)
				dst.Header().Set("Content-Type", "text/event-stream")
				dst.WriteHeader(src.StatusCode)
			}
			if !disconnected {
				out := event.payload(event.OutputFormat, request.ResponseFormat)
				event.addFields(out, request.Model)
				out["created_at"] = event.CreatedAt
				if suffix == "partial_image" {
					out["partial_image_index"] = event.PartialImageIndex
				}
				if writeImagesStreamEvent(dst, request, suffix, out) != nil {
					disconnected = true
				} else if flusher, ok := dst.(http.Flusher); ok {
					flusher.Flush()
				}
			}
		}
		if err != nil {
			if err != io.EOF {
				terminal.Error = &responseError{Code: "upstream_stream_read_error", Message: "Could not read Images stream"}
			}
			break
		}
	}
	if len(completed) == 0 && terminal.Error == nil {
		terminal.Error = &responseError{Code: "upstream_stream_incomplete", Message: ErrIncompleteStream.Error()}
	}
	if terminal.Error != nil && !disconnected {
		if firstOutput.IsZero() {
			return finishImagesFailure(dst, src, request, startedAt, firstByte, firstOutput, terminal, false, nil)
		}
		_ = writeImagesStreamError(dst, terminal.Error)
	}
	metrics := proxyMetrics(startedAt, firstByte, firstOutput, terminal, disconnected)
	metrics.ImageCount = int64(len(completed))
	metrics.ImageSize = size
	return metrics, nil
}
