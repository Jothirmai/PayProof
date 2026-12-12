package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"time"
)

const claudeMessagesURL = "https://api.anthropic.com/v1/messages"

type claudeMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type Claude struct {
	apiKey, model string
	http          *http.Client
	conversation  []claudeMessage
	lastCallID    string
	budget        ClaudeBudget
}

type ClaudeBudget struct {
	InputTokens, OutputTokens int64
	CostMicroUSD              int64
	InputPricePerMillion      int64
	OutputPricePerMillion     int64
}

var claudeModelName = regexp.MustCompile(`^claude-[a-zA-Z0-9_-]{1,100}$`)

func NewClaude(apiKey, model string, budget ClaudeBudget) (*Claude, error) {
	if apiKey == "" || !claudeModelName.MatchString(model) {
		return nil, errors.New("configure an Anthropic key and an explicit Claude model")
	}
	for _, value := range []int64{budget.InputTokens, budget.OutputTokens, budget.CostMicroUSD, budget.InputPricePerMillion, budget.OutputPricePerMillion} {
		if value <= 0 || value > 1_000_000_000 {
			return nil, errors.New("explicit bounded Claude token and cost limits and prices are required")
		}
	}
	return &Claude{apiKey: apiKey, model: model, budget: budget, http: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (client *Claude) Origin() string { return "claude" }

func (client *Claude) Next(ctx context.Context, intent IntentSnapshot, previous *ToolResult) (*ToolCall, error) {
	if len(client.conversation) == 0 && previous == nil {
		body, err := json.Marshal(map[string]any{"task": "Use the reviewed purchase terms and available tools.",
			"merchant_id": intent.MerchantID, "amount_minor": intent.AmountMinor, "currency": intent.Currency, "cart_digest": intent.Digest})
		if err != nil {
			return nil, err
		}
		content, err := json.Marshal(string(body))
		if err != nil {
			return nil, err
		}
		client.conversation = append(client.conversation, claudeMessage{"user", content})
	} else if previous != nil && previous.ID == client.lastCallID && client.lastCallID != "" {
		body, err := json.Marshal(previous)
		if err != nil {
			return nil, err
		}
		content, err := json.Marshal([]map[string]any{{"type": "tool_result", "tool_use_id": previous.ID, "content": string(body)}})
		if err != nil {
			return nil, err
		}
		client.conversation = append(client.conversation, claudeMessage{"user", content})
		client.lastCallID = ""
	} else {
		return nil, errors.New("tool result is missing or does not match the current Claude tool call")
	}
	tools := make([]map[string]any, 0, len(agentTools))
	names := make([]string, 0, len(agentTools))
	for name := range agentTools {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fields := agentTools[name]
		properties, required := make(map[string]any, len(fields)), make([]string, 0, len(fields))
		for field, kind := range fields {
			properties[field] = map[string]string{"type": kind}
			required = append(required, field)
		}
		slices.Sort(required)
		tools = append(tools, map[string]any{"name": name, "input_schema": map[string]any{
			"type": "object", "properties": properties, "required": required, "additionalProperties": false,
		}})
	}
	parameters := map[string]any{
		"model": client.model, "messages": client.conversation, "tools": tools,
		"tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true},
		"system":      "Propose tool calls for one reviewed test purchase. Only a human can approve. Request payment_authorize for the stated terms, then use the returned grant for payment_execute create, confirm, and capture in that order. Stop on denial, an unresolved operation, or unavailable execution.",
	}
	var count struct {
		Input int64 `json:"input_tokens"`
	}
	if err := client.post(ctx, claudeMessagesURL+"/count_tokens", parameters, &count); err != nil {
		return nil, err
	}
	if count.Input <= 0 || count.Input > 1_000_000_000 {
		return nil, errors.New("invalid Claude token estimate")
	}
	input, output := count.Input+count.Input/10+64, min(client.budget.OutputTokens, 256)
	if err := client.reserve(input, output); err != nil {
		return nil, err
	}
	parameters["max_tokens"] = output
	var result struct {
		Content json.RawMessage `json:"content"`
		Stop    string          `json:"stop_reason"`
		Usage   struct {
			Input  int64 `json:"input_tokens"`
			Output int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := client.post(ctx, claudeMessagesURL, parameters, &result); err != nil {
		return nil, err
	}
	if result.Usage.Input <= 0 || result.Usage.Input > input || result.Usage.Output < 0 || result.Usage.Output > output {
		return nil, errors.New("Claude reported token usage outside the reserved bound")
	}
	var blocks []struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(result.Content, &blocks); err != nil {
		return nil, errors.New("invalid Claude content")
	}
	var call *ToolCall
	for _, block := range blocks {
		switch block.Type {
		case "text":
		case "tool_use":
			if call != nil || !toolCallID.MatchString(block.ID) || result.Stop != "tool_use" {
				return nil, errors.New("unexpected Claude tool call group")
			}
			call = &ToolCall{block.ID, block.Name, block.Input}
		default:
			return nil, errors.New("unsupported Claude content block")
		}
	}
	if call != nil {
		client.conversation = append(client.conversation, claudeMessage{"assistant", result.Content})
		client.lastCallID = call.ID
	}
	return call, nil
}

func (client *Claude) reserve(input, output int64) error {
	price := input*client.budget.InputPricePerMillion + output*client.budget.OutputPricePerMillion
	cost := (price + 999999) / 1000000
	if input <= 0 || input > client.budget.InputTokens || output <= 0 || output > client.budget.OutputTokens || cost > client.budget.CostMicroUSD {
		return errors.New("Claude run token or cost budget exhausted")
	}
	client.budget.InputTokens -= input
	client.budget.OutputTokens -= output
	client.budget.CostMicroUSD -= cost
	return nil
}

func (client *Claude) post(ctx context.Context, endpoint string, parameters map[string]any, out any) error {
	request, err := json.Marshal(parameters)
	if err != nil || len(request) > 32768 {
		return errors.New("Claude request exceeded the local run limit")
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(request))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("x-api-key", client.apiKey)
	r.Header.Set("anthropic-version", "2023-06-01")
	response, err := client.http.Do(r)
	if err != nil {
		return errors.New("Claude Messages call failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("Claude Messages call was rejected")
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 65536))
	if err := decoder.Decode(out); err != nil {
		return errors.New("invalid Claude Messages response")
	}
	return nil
}
