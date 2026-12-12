package openai

import (
	"encoding/json"
	"testing"
)

func TestGPT63AstraPreservesRequestAcrossProtocols(t *testing.T) {
	for _, protocol := range []string{"responses", "compact", "websocket"} {
		t.Run(protocol, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hello"}],"reasoning":{"effort":"high"}}`)
			var got []byte
			var metadata RequestBilling
			var err error
			if protocol == "websocket" {
				got, metadata, _, err = prepareResponsesWebSocketFrame(body, 1, "")
			} else {
				got, metadata, err = PrepareRequest(body, protocol == "compact")
			}
			if err != nil {
				t.Fatal(err)
			}
			var payload struct {
				Model     string
				Reasoning struct{ Effort string }
				Input     []json.RawMessage
			}
			if err := json.Unmarshal(got, &payload); err != nil {
				t.Fatal(err)
			}
			if metadata.Model != "gpt-6.3-astra" || payload.Model != "gpt-6.3-astra" || payload.Reasoning.Effort != "high" || len(payload.Input) != 1 {
				t.Fatalf("unexpected request: %s metadata=%+v", got, metadata)
			}
		})
	}
}
