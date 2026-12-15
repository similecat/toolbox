package llm

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrNoLLMPeers is returned when no healthy llm-inference or llm-worker peer is available.
var ErrNoLLMPeers = errors.New("no healthy LLM workers are online")

// APIError represents an application-level HTTP error from an LLM backend (e.g. 400 Bad Request).
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("llm API error (HTTP %d): %s", e.StatusCode, e.Message)
}

// Message represents an OpenAI-compatible chat message (supports text, multimodal parts, and tool calls).
type Message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"` // string or []ContentPart
	Name       string     `json:"name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

// TextContent extracts plain text content from Message.Content.
func (m Message) TextContent() string {
	if s, ok := m.Content.(string); ok {
		return s
	}
	return ""
}

// ContentPart is used for multimodal messages (text + image_url).
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ImageURL holds a data URI or HTTP URL for vision models.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// Tool describes a callable function tool in OpenAI format.
type Tool struct {
	Type     string       `json:"type"` // "function"
	Function ToolFunction `json:"function"`
}

// ToolFunction describes a function signature for LLM tool calling.
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ToolCall is a tool invocation returned by the LLM.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction contains the function name and JSON-encoded arguments.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ChatRequest is an OpenAI /v1/chat/completions request body.
type ChatRequest struct {
	Model       string    `json:"model,omitempty"`
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools,omitempty"`
	ToolChoice  any       `json:"tool_choice,omitempty"`
	Temperature *float64  `json:"temperature,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Stream      bool      `json:"stream"`
}

// ChatResponse is an OpenAI /v1/chat/completions response body.
type ChatResponse struct {
	ID        string   `json:"id"`
	Object    string   `json:"object"`
	Model     string   `json:"model"`
	Choices   []Choice `json:"choices"`
	Usage     Usage    `json:"usage,omitempty"`
	Transport string   `json:"-"` // Populated by Mineclaw: p2p_ipv4, p2p_ipv6, p2p_loopback, p2p_hostname, p2p_public, relay
	PeerID    string   `json:"-"`
}

// Choice is a single completion choice.
type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// Usage holds token accounting.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ModelInfo describes a model discovered from the LLM fleet.
type ModelInfo struct {
	Name          string `json:"name"`
	Slug          string `json:"slug"`
	WorkerID      string `json:"worker_id"`
	ServiceType   string `json:"service_type"`
	TransportHint string `json:"transport_hint"` // "p2p" or "relay"
	ContextLength int    `json:"context_length,omitempty"`
	Vision        bool   `json:"vision,omitempty"`
}

// TransportStats records transport telemetry exposed in status & heartbeats.
type TransportStats struct {
	P2PIPv4OK    int64 `json:"llm_p2p_ipv4_ok"`
	P2PIPv6OK    int64 `json:"llm_p2p_ipv6_ok"`
	P2PDirectOK  int64 `json:"llm_p2p_direct_ok"`
	RelayOK      int64 `json:"llm_relay_fallback_ok"`
	TotalErrors  int64 `json:"llm_total_errors"`
	LastRoute    string `json:"last_route"`
}

// RawMessage helper to parse arguments JSON safely.
func ParseToolArgs(raw string) (map[string]any, error) {
	if raw == "" {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}
