package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNativeImagesTextToImage(t *testing.T) {
	for _, model := range []string{
		"gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
		"gpt-image-2.5-flare-2026-09-08", "gpt-image-2.5-sunburst-2026-09-08",
		"gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "gpt-image-2.6",
	} {
		body := `{"model":"` + model + `","prompt":"draw","size":"1024x1024","quality":"high","complexity":"medium"}`
		forward, _, meta, err := PrepareImagesRequest([]byte(body), "application/json", imagesGenerationsEndpoint)
		if err != nil || meta.Model != model {
			t.Fatalf("model %s: meta=%+v err=%v", model, meta, err)
		}
		var got map[string]string
		if json.Unmarshal(forward, &got) != nil || len(got) != 5 || got["model"] != model || got["prompt"] != "draw" ||
			got["size"] != "1024x1024" || got["quality"] != "high" || got["complexity"] != "medium" {
			t.Fatalf("unexpected native payload %s", forward)
		}
	}
}

func TestNativeImagesRequestFields(t *testing.T) {
	for _, path := range []string{"/v1/images/generations", "/images/edits"} {
		body := `{"model":"gpt-image-2.6-flare","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="},{"url":"https://example.org/ref.png"}],"mask":{"image_url":"mask"},"markup":{"image_url":"markup"},"complexity":"low","quality":"high","output_format":"svg","svg":{"model":"gpt-6-astra","reasoning":{"effort":"high"},"ignored":true},"response_format":"url","custom":true}`
		forward, _, _, err := PrepareImagesRequest([]byte(body), "application/json", path)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"images":[{"image_url":"data:image/png;base64,AA=="},{"image_url":"https://example.org/ref.png"}]`, `"mask":{"image_url":"mask"}`, `"markup":{"image_url":"markup"}`, `"complexity":"low"`, `"quality":"high"`, `"svg":{"model":"gpt-6-astra","reasoning":{"effort":"high"}}`} {
			if !strings.Contains(string(forward), want) {
				t.Fatalf("missing %s in %s", want, forward)
			}
		}
		for _, forbidden := range []string{"response_format", "ignored", "custom", "tools"} {
			if strings.Contains(string(forward), forbidden) {
				t.Fatalf("unexpected %s in %s", forbidden, forward)
			}
		}
	}

	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	for field, value := range map[string]string{"model": "gpt-image-2.6-sunburst", "prompt": "edit", "complexity": "medium", "input_fidelity": "high", "output_format": "gif", "frame_count": "4", "frame_duration_ms": "100", "partial_images": "0", "stream": "true"} {
		if err := w.WriteField(field, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, field := range []string{"image[]", "image[]", "mask", "markup"} {
		part, err := w.CreateFormFile(field, "ref.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(field)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	forward, req, meta, err := PrepareImagesRequest(form.Bytes(), w.FormDataContentType(), "/v1/images/edits")
	if err != nil || !meta.Stream || !req.IsEdit() || len(req.InputImages) != 2 {
		t.Fatalf("request=%+v err=%v", req, err)
	}
	for _, want := range []string{`"frame_count":4`, `"frame_duration_ms":100`, `"partial_images":0`, `"stream":true`, `"input_fidelity":"high"`, `"complexity":"medium"`, `"markup":{"image_url":"data:`, `"mask":{"image_url":"data:`} {
		if !strings.Contains(string(forward), want) {
			t.Fatalf("missing %s in %s", want, forward)
		}
	}
}

func TestNativeImagesRejectInvalidInput(t *testing.T) {
	for _, option := range []string{
		`"images":[]`, `"images":"bad"`, `"image":[]`, `"images":[{"file_id":"id"}]`, `"images":["url",{}]`,
		`"mask":{"image_url":"mask"}`, `"markup":{"image_url":"markup"}`, `"image":"url","markup":{}`,
		`"image":"url","markup":"not an object"`, `"image":"url","markup":{"file_id":"file-1"}`,
		`"frame_count":2.5`, `"frame_duration_ms":"100"`, `"svg":{"reasoning":"high"}`,
	} {
		body := `{"model":"gpt-image-2.6-flare","prompt":"draw",` + option + `}`
		if _, _, _, err := PrepareImagesRequest([]byte(body), "application/json", imagesGenerationsEndpoint); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
	forward, req, _, err := PrepareImagesRequest([]byte(`{"prompt":"draw"}`), "application/json", imagesGenerationsEndpoint)
	if err != nil || req.Model != "gpt-image-2" || !bytes.Contains(forward, []byte(`"type":"image_generation"`)) {
		t.Fatalf("default changed: %s err=%v", forward, err)
	}
	if _, _, _, err := PrepareImagesRequest([]byte(`{"model":"gpt-image-1","prompt":"draw","frame_count":3}`), "application/json", imagesGenerationsEndpoint); err == nil {
		t.Fatal("native-only options silently dropped")
	}
}

func nativeImageResponse(mediaType, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {mediaType}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestNativeImagesReportedModel(t *testing.T) {
	const model = "gpt-image-2-codex"
	for _, test := range []struct {
		name, body, want string
	}{
		{"response", `{"model":"gpt-image-2-codex","data":[{"b64_json":"AA=="}]}`, model},
		{"item", `{"model":"gpt-image-2.6-sunburst","data":[{"model":"gpt-image-2-codex","b64_json":"AA=="}]}`, model},
		{"unreported", `{"data":[{"b64_json":"AA=="}]}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				rec := httptest.NewRecorder()
				req := ImagesRequest{Model: "gpt-image-2.6-sunburst", Stream: stream, Endpoint: imagesGenerationsEndpoint}
				metrics, err := CopyImagesResponse(rec, nativeImageResponse("application/json", test.body), time.Now(), req)
				if err != nil || metrics.UpstreamModel != test.want || !strings.Contains(rec.Body.String(), `"model":"`+test.want+`"`) {
					t.Fatalf("stream=%v metrics=%+v err=%v body=%s", stream, metrics, err, rec.Body)
				}
			}
		})
	}
}

func TestNativeImagesPerImageMetadata(t *testing.T) {
	const body = `{"model":"gpt-image-2.6-flare","size":"3840x2160","quality":"high","data":[
		{"b64_json":"AA==","model":"gpt-image-2-codex","size":"1086x1448","quality":"low"},
		{"b64_json":"AQ=="}]}`
	rec := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(rec, nativeImageResponse("application/json", body), time.Now(), ImagesRequest{Model: "gpt-image-2.6-flare"})
	if err != nil || metrics.ImageCount != 2 || metrics.UpstreamModel != "gpt-image-2-codex" || metrics.OutputImageSize != "1086x1448" || metrics.OutputImageQuality != "low" {
		t.Fatalf("metrics=%+v err=%v", metrics, err)
	}
	var response struct {
		imageOutput
		Data []imageOutput `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	first := imageOutput{Model: "gpt-image-2-codex", Size: "1086x1448", Quality: "low"}
	second := imageOutput{Model: "gpt-image-2.6-flare", Size: "3840x2160", Quality: "high"}
	if response.imageOutput != first || len(response.Data) != 2 || response.Data[0] != first || response.Data[1] != second {
		t.Fatalf("response: %+v", response)
	}
}

func TestNativeImagesStream(t *testing.T) {
	const partial = `data: {"type":"image_generation.partial_image","partial_image_index":0,"model":"preview","size":"512x512","quality":"low","b64_json":"AA==","output_format":"gif"}` + "\n\n"
	const completed = `data: {"type":"image_generation.completed","model":"gpt-image-2-codex","quality":"high","size":"3840x2160","output_format":"gif","b64_json":"AQ==","usage":{"input_tokens":12,"output_tokens":24}}` + "\n\n"
	request := ImagesRequest{Model: "gpt-image-2.6-flare", Stream: true, Endpoint: imagesEditsEndpoint, ResponseFormat: "url"}
	rec := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(rec, nativeImageResponse("text/event-stream", partial+completed+completed+"data: [DONE]\n\n"), time.Now(), request)
	got := rec.Body.String()
	if err != nil || metrics.UpstreamModel != "gpt-image-2-codex" || metrics.OutputImageSize != "3840x2160" || metrics.OutputImageQuality != "high" ||
		!strings.Contains(got, `"model":"gpt-image-2-codex"`) || metrics.ImageCount != 1 || metrics.ImageSize != "3840x2160" || metrics.ImageOutputTokens != 24 || !strings.Contains(got, "event: image_edit.partial_image") || strings.Count(got, "event: image_edit.completed") != 1 || !strings.Contains(got, "data:image/gif;base64,AQ==") {
		t.Fatalf("metrics=%+v err=%v body=%s", metrics, err, got)
	}
	disconnected := &failingResponseWriter{}
	metrics, err = CopyImagesResponse(disconnected, nativeImageResponse("text/event-stream", partial+completed), time.Now(), request)
	if err != nil || disconnected.writes != 1 || !metrics.ClientDisconnected || metrics.UpstreamModel != "gpt-image-2-codex" || metrics.ImageCount != 1 || metrics.OutputTokens != 24 {
		t.Fatalf("disconnect: metrics=%+v err=%v", metrics, err)
	}
	for _, stream := range []string{partial, completed + `data: {"type":"error","error":{"type":"server_error","code":"overloaded","message":"busy"}}` + "\n\n"} {
		rec = httptest.NewRecorder()
		metrics, err = CopyImagesResponse(rec, nativeImageResponse("text/event-stream", stream), time.Now(), request)
		if err != nil || metrics.ErrorStatusCode != 502 || !strings.Contains(rec.Body.String(), "event: error") {
			t.Fatalf("must not replay after output: metrics=%+v err=%v", metrics, err)
		}
		if strings.HasPrefix(stream, completed) && metrics.ImageCount != 1 {
			t.Fatalf("lost completed image: %+v", metrics)
		}
	}
}

func TestNativeImagesJSON(t *testing.T) {
	req := ImagesRequest{Model: "gpt-image-2.6-sunburst", Endpoint: imagesGenerationsEndpoint, ResponseFormat: "url"}
	body := `{"created":1700000000,"output_format":"svg","size":"1024x1024","data":[{"b64_json":"AA==","revised_prompt":"test"}],"usage":{"input_tokens":5,"output_tokens":12}}`
	rec := httptest.NewRecorder()
	metrics, err := CopyImagesResponse(rec, nativeImageResponse("application/json", body), time.Now(), req)
	if err != nil || metrics.ImageCount != 1 || !json.Valid(rec.Body.Bytes()) || !strings.Contains(rec.Body.String(), "data:image/svg+xml;base64,AA==") || !strings.Contains(rec.Body.String(), `"revised_prompt":"test"`) {
		t.Fatalf("metrics=%+v err=%v body=%s", metrics, err, rec.Body.String())
	}
	for _, body := range []string{`{}`, `{"data":[]}`, `{"data":[{"b64_json":""}]}`, `{"data":[{"b64_json":1}]}`, `not json`} {
		rec = httptest.NewRecorder()
		metrics, err = CopyImagesResponse(rec, nativeImageResponse("application/json", body), time.Now(), req)
		var failover *StreamFailoverError
		if !errors.As(err, &failover) || metrics.ErrorStatusCode != 502 || metrics.ImageCount != 0 || rec.Body.Len() != 0 {
			t.Fatalf("invalid body=%q metrics=%+v err=%v", body, metrics, err)
		}
	}
	rec = httptest.NewRecorder()
	metrics, err = CopyImagesResponse(rec, nativeImageResponse("application/json", `{"error":{"code":"content_policy_violation","message":"rejected"}}`), time.Now(), req)
	if err != nil || rec.Code != 400 || metrics.ImageCount != 0 || metrics.ErrorCode != "content_policy_violation" {
		t.Fatalf("metrics=%+v err=%v", metrics, err)
	}
}
