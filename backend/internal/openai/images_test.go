package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPrepareImagesGenerationRequest(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat","n":2,"size":"2048x1152","quality":"high","response_format":"url","output_format":"webp"}`)
	forward, request, metadata, err := PrepareImagesRequest(body, "application/json", "/v1/images/generations")
	if err != nil {
		t.Fatal(err)
	}
	if request.Model != "gpt-image-2" || request.N != 2 || request.ResponseFormat != "url" || metadata.Model != "gpt-image-2" {
		t.Fatalf("request = %+v, metadata = %+v", request, metadata)
	}
	if metadata.PromptCacheKey != "openai-images|/v1/images/generations|gpt-image-2|2048x1152|draw a cat" {
		t.Fatalf("prompt cache key = %q", metadata.PromptCacheKey)
	}
	var payload struct {
		Model      string `json:"model"`
		Stream     bool   `json:"stream"`
		ToolChoice struct {
			Type string `json:"type"`
		} `json:"tool_choice"`
		Tools []struct {
			Type         string `json:"type"`
			Action       string `json:"action"`
			Model        string `json:"model"`
			N            int    `json:"n"`
			Size         string `json:"size"`
			Quality      string `json:"quality"`
			OutputFormat string `json:"output_format"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(forward, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Model != "gpt-5.6-luna" || !payload.Stream || payload.ToolChoice.Type != "image_generation" || len(payload.Tools) != 1 {
		t.Fatalf("forward payload = %+v", payload)
	}
	tool := payload.Tools[0]
	if tool.Type != "image_generation" || tool.Action != "generate" || tool.Model != "gpt-image-2" || tool.N != 2 || tool.Size != "2048x1152" || tool.Quality != "high" || tool.OutputFormat != "webp" {
		t.Fatalf("tool = %+v", tool)
	}
}

func TestPrepareImagesMultipartEditRequest(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("model", "gpt-image-1.5")
	_ = writer.WriteField("prompt", "replace the sky")
	image, _ := writer.CreateFormFile("image", "source.png")
	_, _ = image.Write([]byte("image bytes"))
	mask, _ := writer.CreateFormFile("mask", "mask.png")
	_, _ = mask.Write([]byte("mask bytes"))
	_ = writer.Close()
	forward, request, _, err := PrepareImagesRequest(body.Bytes(), writer.FormDataContentType(), "/images/edits")
	if err != nil {
		t.Fatal(err)
	}
	if !request.IsEdit() || len(request.InputImages) != 1 || !strings.HasPrefix(request.InputImages[0], "data:") || !strings.HasPrefix(request.MaskImage, "data:") {
		t.Fatalf("request = %+v", request)
	}
	var payload struct {
		Model string `json:"model"`
		Tools []struct {
			Action string `json:"action"`
			Mask   struct {
				ImageURL string `json:"image_url"`
			} `json:"input_image_mask"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(forward, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Model != "gpt-5.6-luna" {
		t.Fatalf("forward model = %q, want gpt-5.6-luna", payload.Model)
	}
	if payload.Tools[0].Action != "edit" || !strings.HasPrefix(payload.Tools[0].Mask.ImageURL, "data:") {
		t.Fatalf("tool = %+v", payload.Tools[0])
	}
}

func TestPrepareImagesRequestRejectsNonImageModel(t *testing.T) {
	_, _, _, err := PrepareImagesRequest([]byte(`{"model":"gpt-5.4","prompt":"draw"}`), "application/json", "/v1/images/generations")
	if err == nil {
		t.Fatal("non-image model was accepted")
	}
}

func TestCopyImagesResponseAsJSON(t *testing.T) {
	body := `data: {"type":"response.completed","response":{"created_at":1710000000,"model":"gpt-5.4-mini","usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":12}},"tool_usage":{"image_gen":{"input_tokens":46,"output_tokens":2459,"output_tokens_details":{"image_tokens":2459},"images":1}},"output":[{"type":"image_generation_call","result":"aW1hZ2U=","revised_prompt":"a cat","output_format":"png","size":"1024x1024","quality":"high"}]}}` + "\n\n"
	source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	recorder := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(recorder, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2"})
	if err != nil {
		t.Fatal(err)
	}
	if metrics.UpstreamModel != "" || metrics.OutputImageSize != "1024x1024" || metrics.OutputImageQuality != "high" ||
		metrics.ImageCount != 1 || metrics.InputTokens != 46 || metrics.OutputTokens != 2459 || metrics.ImageOutputTokens != 2459 {
		t.Fatalf("metrics = %+v", metrics)
	}
	var response struct {
		Created int64  `json:"created"`
		Model   string `json:"model"`
		Size    string `json:"size"`
		Data    []struct {
			B64JSON       string `json:"b64_json"`
			RevisedPrompt string `json:"revised_prompt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Created != 1710000000 || response.Model != "" || !strings.Contains(recorder.Body.String(), `"model":""`) || response.Size != "1024x1024" || len(response.Data) != 1 || response.Data[0].B64JSON != "aW1hZ2U=" || response.Data[0].RevisedPrompt != "a cat" {
		t.Fatalf("response = %+v", response)
	}
}

func TestCopyImagesResponseUsesOutputItemDoneResult(t *testing.T) {
	body := `data: {"type":"response.output_item.done","item":{"id":"ig_1","type":"image_generation_call","result":"aW1hZ2U=","revised_prompt":"a cat","output_format":"png","size":"1024x1024","background":"opaque","quality":"high","model":"gpt-image-2-codex"}}` + "\n\n" +
		`data: {"type":"response.completed","response":{"created_at":1710000000,"model":"gpt-5.4-mini","tool_usage":{"image_gen":{"input_tokens":46,"output_tokens":2459,"output_tokens_details":{"image_tokens":2459}}},"output":[{"type":"image_generation_call"}]}}` + "\n\n"
	source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	recorder := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(recorder, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2"})
	if err != nil {
		t.Fatal(err)
	}
	if metrics.UpstreamModel != "gpt-image-2-codex" || metrics.ImageCount != 1 || metrics.ImageSize != "1024x1024" {
		t.Fatalf("metrics = %+v", metrics)
	}
	var response struct {
		Created int64  `json:"created"`
		Model   string `json:"model"`
		Size    string `json:"size"`
		Data    []struct {
			B64JSON       string `json:"b64_json"`
			RevisedPrompt string `json:"revised_prompt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Created != 1710000000 || response.Model != "gpt-image-2-codex" || response.Size != "1024x1024" || len(response.Data) != 1 || response.Data[0].B64JSON != "aW1hZ2U=" || response.Data[0].RevisedPrompt != "a cat" {
		t.Fatalf("response = %+v", response)
	}
}

func TestImagesCompletedMatchesReportedMetadataByItemID(t *testing.T) {
	body := `data: {"type":"response.output_item.done","item":{"id":"ig_1","type":"image_generation_call","model":"gpt-image-2-codex","quality":"low","size":"1024x1024"}}

data: {"type":"response.completed","response":{"model":"gpt-5.6-luna","output":[{"id":"ig_1","type":"image_generation_call","quality":"high","result":"AA=="},{"id":"ig_2","type":"image_generation_call","result":"AQ=="}]}}

`
	rec := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(rec, nativeImageResponse("text/event-stream", body), time.Now(), ImagesRequest{Model: "gpt-image-2", Stream: true})
	if err != nil || metrics.ImageCount != 2 || metrics.UpstreamModel != "gpt-image-2-codex" || metrics.OutputImageQuality != "high" || metrics.OutputImageSize != "1024x1024" {
		t.Fatalf("metrics=%+v err=%v", metrics, err)
	}
	got := rec.Body.String()
	if strings.Count(got, `"model":"gpt-image-2-codex"`) != 1 || strings.Count(got, `"model":""`) != 1 || strings.Contains(got, "gpt-5.6-luna") {
		t.Fatal(got)
	}
}

func TestCopyImagesResponseStreamsImageEvents(t *testing.T) {
	body := "data: {\"type\":\"response.created\",\"response\":{\"created_at\":1710000000}}\n\n" +
		"data: {\"type\":\"response.image_generation_call.partial_image\",\"partial_image_index\":0,\"partial_image_b64\":\"cGFydA==\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"created_at\":1710000000,\"model\":\"gpt-5.4-mini\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2},\"tool_usage\":{\"image_gen\":{\"input_tokens\":3,\"output_tokens\":4,\"images\":1}},\"output\":[{\"type\":\"image_generation_call\",\"result\":\"ZmluYWw=\",\"output_format\":\"png\"}]}}\n\n"
	source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	recorder := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(recorder, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2", Stream: true, Size: "3840x2160", Quality: "high"})
	if err != nil {
		t.Fatal(err)
	}
	got := recorder.Body.String()
	if !strings.Contains(got, "event: image_generation.partial_image") || !strings.Contains(got, `"partial_image_index":0`) || !strings.Contains(got, "event: image_generation.completed") || !strings.Contains(got, `"b64_json":"ZmluYWw="`) || !strings.Contains(got, `"model":""`) {
		t.Fatalf("stream = %s", got)
	}
	if metrics.UpstreamModel != "" || metrics.OutputImageSize != "" || metrics.OutputImageQuality != "" || metrics.ImageSize != "3840x2160" {
		t.Fatalf("unreported output must stay separate from billing: %+v", metrics)
	}
}

func TestCopyImagesResponseDrainsTerminalUsageAfterClientDisconnect(t *testing.T) {
	body := "data: {\"type\":\"response.created\",\"response\":{\"created_at\":1710000000}}\n\n" +
		"data: {\"type\":\"response.image_generation_call.partial_image\",\"partial_image_index\":0,\"partial_image_b64\":\"cGFydA==\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"created_at\":1710000000,\"model\":\"gpt-5.4-mini\",\"tool_usage\":{\"image_gen\":{\"input_tokens\":3,\"output_tokens\":4,\"output_tokens_details\":{\"image_tokens\":4},\"images\":1}},\"output\":[{\"type\":\"image_generation_call\",\"result\":\"ZmluYWw=\",\"output_format\":\"png\"}]}}\n\n"
	source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	destination := &failingResponseWriter{}
	metrics, err := CopyImagesResponse(destination, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	if !metrics.ClientDisconnected || destination.writes != 1 {
		t.Fatalf("disconnect metrics = %+v, writes = %d", metrics, destination.writes)
	}
	if metrics.InputTokens != 3 || metrics.OutputTokens != 4 || metrics.ImageOutputTokens != 4 || metrics.ImageCount != 1 {
		t.Fatalf("terminal usage was not drained: %+v", metrics)
	}
}

func TestCopyImagesResponseReturnsFailoverForRetryableTerminalFailure(t *testing.T) {
	body := `data: {"type":"response.failed","response":{"model":"gpt-5.4-mini","error":{"code":"rate_limit_exceeded","message":"limited"}}}` + "\n\n"
	source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	recorder := httptest.NewRecorder()
	_, err := CopyImagesResponse(recorder, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2"})
	failover, ok := err.(*StreamFailoverError)
	if !ok || failover.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("error = %#v", err)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("body = %s", recorder.Body.String())
	}
}

func TestCopyImagesResponseReturnsFailoverForErrorEvent(t *testing.T) {
	body := `data: {"type":"error","error":{"type":"server_error","code":"upstream_error","message":"temporary image failure"}}` + "\n\n"
	source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	recorder := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(recorder, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2"})
	failover, ok := err.(*StreamFailoverError)
	if !ok || failover.StatusCode != http.StatusBadGateway {
		t.Fatalf("error = %#v", err)
	}
	if metrics.ErrorCode != "upstream_error" || metrics.ErrorMessage != "temporary image failure" || recorder.Body.Len() != 0 {
		t.Fatalf("metrics = %+v, body = %q", metrics, recorder.Body.String())
	}
}

func TestCopyImagesResponseClassifiesIncompleteEvent(t *testing.T) {
	tests := []struct {
		name       string
		reason     string
		wantStatus int
		wantRetry  bool
	}{
		{name: "generation truncated", reason: "max_output_tokens", wantStatus: http.StatusBadGateway, wantRetry: true},
		{name: "content filter", reason: "content_filter", wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := `data: {"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"` + test.reason + `"}}}` + "\n\n"
			source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
			recorder := httptest.NewRecorder()
			metrics, err := CopyImagesResponse(recorder, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2"})
			var failover *StreamFailoverError
			if test.wantRetry {
				var ok bool
				failover, ok = err.(*StreamFailoverError)
				if !ok || failover.StatusCode != test.wantStatus || recorder.Body.Len() != 0 {
					t.Fatalf("error = %#v, body = %q", err, recorder.Body.String())
				}
			} else {
				if err != nil || recorder.Code != test.wantStatus || !strings.Contains(recorder.Body.String(), "content_policy_violation") {
					t.Fatalf("error = %#v, status = %d, body = %q", err, recorder.Code, recorder.Body.String())
				}
			}
			if metrics.ErrorCode == "" || metrics.ErrorMessage == "" {
				t.Fatalf("metrics = %+v", metrics)
			}
		})
	}
}

func TestCopyImagesResponseTreatsTextRefusalAsClientError(t *testing.T) {
	body := `data: {"type":"response.completed","response":{"created_at":1710000000,"model":"gpt-5.4-mini","output":[{"type":"message","content":[{"type":"output_text","text":"This image request was rejected by policy."}]}]}}` + "\n\n"
	source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	recorder := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(recorder, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2"})
	if err != nil || recorder.Code != http.StatusBadRequest {
		t.Fatalf("error = %#v, status = %d, body = %q", err, recorder.Code, recorder.Body.String())
	}
	if metrics.ErrorCode != "content_policy_violation" || !strings.Contains(recorder.Body.String(), "rejected by policy") {
		t.Fatalf("metrics = %+v, body = %q", metrics, recorder.Body.String())
	}
}

func TestCopyImagesResponseRecordsStructuredNoOutputError(t *testing.T) {
	body := `data: {"type":"response.completed","response":{"created_at":1710000000,"model":"gpt-5.4-mini","output":[]}}` + "\n\n"
	source := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	recorder := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(recorder, source, time.Now(), ImagesRequest{Endpoint: imagesGenerationsEndpoint, Model: "gpt-image-2"})
	failover, ok := err.(*StreamFailoverError)
	if !ok || failover.StatusCode != http.StatusBadGateway {
		t.Fatalf("error = %#v", err)
	}
	if metrics.ErrorCode != "no_image_output" || metrics.ErrorMessage != "Upstream completed without image output" {
		t.Fatalf("metrics = %+v", metrics)
	}
}
