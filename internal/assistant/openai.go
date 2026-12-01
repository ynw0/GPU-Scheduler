package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gpu-scheduler/internal/config"
)

// Message 是一轮对话或一次工具调用。
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatResponse struct {
	Choices []struct {
		Message Message `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Complete 调用 OpenAI 兼容的 chat/completions。
func Complete(ctx context.Context, cfg config.Assistant, messages []Message, tools json.RawMessage) (Message, error) {
	body := map[string]any{
		"model":       cfg.Model,
		"temperature": 0.2,
		"messages":    messages,
	}
	if len(tools) > 0 {
		body["tools"] = json.RawMessage(tools)
		body["tool_choice"] = "auto"
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return Message{}, err
	}
	endpoint := strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return Message{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	client := &http.Client{Timeout: 90 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return Message{}, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return Message{}, err
	}
	var parsed chatResponse
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return Message{}, fmt.Errorf("助手接口返回无法解析（HTTP %d）", resp.StatusCode)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return Message{}, fmt.Errorf("%s", parsed.Error.Message)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Message{}, fmt.Errorf("助手接口 HTTP %d", resp.StatusCode)
	}
	if len(parsed.Choices) == 0 {
		return Message{}, fmt.Errorf("助手接口没有返回内容")
	}
	return parsed.Choices[0].Message, nil
}
