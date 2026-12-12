package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type modelTransport func(*http.Request) (*http.Response, error)

func (transport modelTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestClaudeClientCorrelatesToolsAndReservesCost(t *testing.T) {
	client, err := NewClaude("local-test", "claude-test", ClaudeBudget{InputTokens: 1000, OutputTokens: 512,
		CostMicroUSD: 1000, InputPricePerMillion: 1_000_000, OutputPricePerMillion: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	paid, counts := 0, 0
	client.http.Transport = modelTransport(func(r *http.Request) (*http.Response, error) {
		t.Helper()
		if r.URL.Host != "api.anthropic.com" || r.Header.Get("x-api-key") != "local-test" {
			t.Fatalf("unexpected destination or credential handling: %s", r.URL.Host)
		}
		var body struct {
			MaxTokens int             `json:"max_tokens"`
			Messages  []claudeMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		response := `{"input_tokens":100}`
		switch r.URL.Path {
		case "/v1/messages/count_tokens":
			counts++
			if body.MaxTokens != 0 {
				t.Fatal("count endpoint should not receive a generation limit")
			}
		case "/v1/messages":
			paid++
			if body.MaxTokens != 256 {
				t.Fatal("unit request exceeded its reservation")
			}
			if paid == 1 {
				response = `{"stop_reason":"tool_use","usage":{"input_tokens":99,"output_tokens":15},"content":[{"type":"tool_use","id":"toolu_fixture","name":"catalog_search","input":{}}]}`
			} else {
				if len(body.Messages) != 3 || body.Messages[2].Role != "user" || !strings.Contains(string(body.Messages[2].Content), `"tool_use_id":"toolu_fixture"`) {
					t.Fatalf("tool result did not bind its model-issued ID: %+v", body.Messages)
				}
				response = `{"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":3},"content":[{"type":"text","text":"Done"}]}`
			}
		default:
			t.Fatal("unexpected Anthropic path")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	intent := IntentSnapshot{IntentTerms: IntentTerms{MerchantID: "local", AmountMinor: 2500, Currency: "usd"}}
	call, err := client.Next(context.Background(), intent, nil)
	if err != nil || call == nil || call.ID != "toolu_fixture" {
		t.Fatalf("model tool: %+v %v", call, err)
	}
	if _, err := client.Next(context.Background(), intent, &ToolResult{ID: "wrong", Status: "ok"}); err == nil || paid != 1 {
		t.Fatal("unmatched result reached Claude transport")
	}
	call, err = client.Next(context.Background(), intent, &ToolResult{ID: "toolu_fixture", Status: "ok"})
	if err != nil || call != nil || paid != 2 || counts != 2 {
		t.Fatalf("terminal model turn: %+v %v, paid=%d counts=%d", call, err, paid, counts)
	}
	if err := client.reserve(100, 1); err == nil {
		t.Fatal("the exhausted output cap admitted another call")
	}
}
