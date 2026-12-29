package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sharesub/sharesub/backend/internal/application"
	"github.com/sharesub/sharesub/backend/internal/domain"
	"github.com/sharesub/sharesub/backend/internal/openai"
	"github.com/sharesub/sharesub/backend/internal/security"
)

func TestNativeImagesGateway(t *testing.T) {
	manager, err := security.New(make([]byte, 32), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	credential := domain.GatewayCredential{
		APIKeyID: "key", Member: domain.Member{ID: "member", UserID: "user", ShareBasisPoints: 10_000},
		Plan:           domain.Plan{ID: "plan", AllocationMode: domain.AllocationFixed},
		Account:        domain.Account{ID: "account", OwnerUserID: "owner", ChatGPTAccountID: "chatgpt", CodexFingerprintMode: "device"},
		TokenExpiresAt: time.Now().Add(time.Hour), AccountBindingGeneration: 7,
	}
	credential.AccessTokenCiphertext, err = manager.Encrypt("access", []byte("owner:chatgpt:access"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		model, path string
		stream      bool
		status      int
	}{
		{"gpt-image-2.5-flare", "/images/generations", false, 200},
		{"gpt-image-2.5-sunburst", "/v1/images/edits", true, 200},
		{"gpt-image-2.6-flare", "/v1/images/generations", true, 200},
		{"gpt-image-2.6-sunburst", "/images/edits", false, 200},
		{"gpt-image-2.6-flare", "/v1/images/edits", false, 404},
	} {
		t.Run(test.model+test.path, func(t *testing.T) {
			store := &gatewayHandlerStore{credential: credential}
			calls := 0
			client := &http.Client{Transport: gatewayTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != "https://chatgpt.com/backend-api/codex"+strings.TrimPrefix(test.path, "/v1") {
					t.Fatalf("unexpected URL %s", r.URL)
				}
				accept := "application/json"
				if test.stream {
					accept = "text/event-stream"
				}
				if r.Header.Get("Accept") != accept || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("OpenAI-Beta") != "" {
					t.Fatal("invalid native image protocol headers")
				}
				if r.Header.Get("Authorization") != "Bearer access" || r.Header.Get("Chatgpt-Account-Id") != "chatgpt" || r.Header.Get("X-Codex-Installation-Id") == "" {
					t.Fatal("missing account headers")
				}
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if payload["model"] != test.model || payload["prompt"] != "draw" || payload["complexity"] != "high" ||
					payload["size"] != "2448x3264" || payload["quality"] != "high" ||
					payload["images"] == nil || payload["n"] != float64(2) || (payload["stream"] == true) != test.stream {
					t.Fatalf("upstream body: %+v", payload)
				}
				for _, field := range []string{"tools", "client_metadata", "response_format", "reasoning"} {
					if _, present := payload[field]; present {
						t.Fatalf("unexpected field %s in native request", field)
					}
				}
				headers := make(http.Header)
				headers.Set("Content-Type", "application/json; charset=utf-8")
				headers.Set("X-Codex-Primary-Used-Percent", "25")
				headers.Set("X-Codex-Primary-Reset-After-Seconds", "600")
				headers.Set("X-Codex-Primary-Window-Minutes", "300")
				body := `{"created":1710000000,"output_format":"webp","size":"1086x1448","quality":"low","data":[{"model":"gpt-image-2-codex","b64_json":"AA=="},{"model":"gpt-image-2-codex","b64_json":"AQ=="}],"usage":{
  "input_tokens":100,"input_tokens_details":{"image_tokens":80,"cached_tokens":10},"output_tokens":40,"total_tokens":140}}`
				if test.status == 404 {
					body = `{"error":{"code":"model_not_found","message":"unknown image model"}}`
				}
				return &http.Response{StatusCode: test.status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			service := application.NewService(store, manager, nil, 0, "", "")
			server := New(service, openai.NewGateway(client), slog.New(slog.NewTextHandler(io.Discard, nil)))
			body, _ := json.Marshal(map[string]any{
				"model": test.model, "prompt": "draw", "complexity": "high", "image": "https://example.org/ref.png",
				"size": "2448x3264", "quality": "high", "n": 2, "stream": test.stream, "response_format": "url", "tools": []any{}, "reasoning": true,
			})
			req := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer sk-sharesub-test")
			req.Header.Set("OpenAI-Beta", "test")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			got := rec.Body.String()
			if calls != 1 || rec.Code != test.status {
				t.Fatalf("calls=%d status=%d body=%s", calls, rec.Code, got)
			}
			metric := store.metric
			if metric.RequestedModel != test.model || metric.BillingModel != test.model || metric.RequestedImageSize != "2448x3264" || metric.RequestedImageQuality != "high" {
				t.Fatalf("request metrics: %+v", metric)
			}
			if test.status == 404 {
				if !strings.Contains(got, "model_not_found") || metric.ImageCount != 0 || metric.UpstreamModel != "" || metric.OutputImageSize != "" || metric.OutputImageQuality != "" {
					t.Fatalf("unexpected failure %s", got)
				}
				return
			}
			if !strings.Contains(got, "data:image/webp;base64,AQ==") || strings.Count(got, `"usage"`) != 1 || !strings.Contains(got, `"total_tokens":140`) {
				t.Fatalf("body: %s", got)
			}
			if !strings.Contains(got, `"model":"gpt-image-2-codex"`) || strings.Contains(got, test.model) || !strings.Contains(got, `"size":"1086x1448"`) || !strings.Contains(got, `"quality":"low"`) {
				t.Fatalf("output metadata: %s", got)
			}
			if test.stream {
				event := "image_generation.completed"
				if strings.HasSuffix(test.path, "/edits") {
					event = "image_edit.completed"
				}
				if strings.Count(got, "event: "+event) != 2 {
					t.Fatal(got)
				}
				for _, line := range strings.Split(got, "\n") {
					if strings.HasPrefix(line, "data: ") && !json.Valid([]byte(strings.TrimPrefix(line, "data: "))) {
						t.Fatalf("broken SSE event %q", line)
					}
				}
			} else if !json.Valid(rec.Body.Bytes()) {
				t.Fatal(got)
			}
			if metric.UpstreamModel != "gpt-image-2-codex" || metric.OutputImageSize != "1086x1448" || metric.OutputImageQuality != "low" ||
				metric.ImageCount != 2 || metric.ImageSize != "1086x1448" || metric.AccountCostMicros != 402_000 || metric.TokenUsage.ImageInputTokens != 80 ||
				metric.TokenUsage.ImageOutputTokens != 40 || metric.TokenUsage.CachedTokens != 10 || strings.Join(store.calls, ",") != "metric,quota" {
				t.Fatalf("metric=%+v calls=%v", metric, store.calls)
			}
		})
	}
}
