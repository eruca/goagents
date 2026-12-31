package openaiapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/eruca/goagents/goagent/ports"
)

type Config struct {
	BaseURL    string
	APIKey     string
	Model      string
	HTTPClient *http.Client
	Headers    map[string]string
	Limits     Limits
	// KeepThinkTags leaves <think>...</think> blocks in the content instead
	// of moving them to the response's Reasoning (see ports.SplitThinkTags).
	// Reasoning a server returns in reasoning_content or reasoning is always
	// kept apart.
	KeepThinkTags bool
	// SendReasoning sends an assistant message's Reasoning back as
	// reasoning_content, for servers that want reasoning returned within a
	// tool-call loop. Leave it off for servers that reject the field, such as
	// DeepSeek.
	SendReasoning bool
	// ReasoningEffort, when set, is sent as reasoning_effort (for example
	// "none", "minimal", "low", "medium" or "high") to steer how much a
	// reasoning model thinks. Empty leaves it to the server. Servers that do
	// not know the field may reject the request.
	ReasoningEffort string
}

// Limits bounds provider requests and responses. A zero field disables that bound.
type Limits struct {
	MaxOutputTokens  int
	MaxRequestBytes  int
	MaxResponseBytes int
}

type Client struct {
	config         Config
	http           *http.Client
	endpoint       string
	limits         Limits
	preopenedThink bool
}

func New(config Config) (*Client, error) {
	limits := config.Limits
	if limits.MaxOutputTokens < 0 || limits.MaxRequestBytes < 0 || limits.MaxResponseBytes < 0 {
		return nil, newProviderError("configuration_error", false, ErrInvalidConfig)
	}
	if config.BaseURL == "" {
		return nil, newProviderError("configuration_error", false, ErrInvalidConfig)
	}
	if config.Model == "" {
		return nil, newProviderError("configuration_error", false, ErrInvalidConfig)
	}
	endpoint, err := chatCompletionsURL(config.BaseURL)
	if err != nil {
		return nil, newProviderError("configuration_error", false, ErrInvalidConfig)
	}
	httpClient := config.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	clientCopy := *httpClient
	originalCheckRedirect := clientCopy.CheckRedirect
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameOrigin(req.URL, via[0].URL) {
			return newProviderError("redirect_blocked", true, ErrRedirectBlocked)
		}
		if originalCheckRedirect != nil {
			return originalCheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return newProviderError("redirect_blocked", true, ErrRedirectBlocked)
		}
		return nil
	}
	return &Client{config: config, http: &clientCopy, endpoint: endpoint, limits: limits}, nil
}

// WithPreopenedThink returns a copy for templates that open <think> in the
// prompt. Content starts as reasoning until </think>, even across chunks.
// Without the closing tag all content is reasoning. Dedicated reasoning
// fields and Config.KeepThinkTags take precedence. Use the returned client
// for both Chat and ChatStream.
func (c *Client) WithPreopenedThink() *Client {
	clone := *c
	clone.preopenedThink = true
	return &clone
}

func (c *Client) Chat(ctx context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	payload, err := c.providerRequestPayload(req)
	if err != nil {
		return nil, err
	}
	resp, err := c.post(ctx, payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := readResponseBody(resp, c.limits.MaxResponseBytes)
	if err != nil {
		return nil, err
	}
	return c.parseChatResponse(data)
}

// post sends a chat completions body and returns a successful response.
func (c *Client) post(ctx context.Context, payload []byte) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, newProviderError("configuration_error", false, ErrInvalidConfig)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.config.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	}
	for key, value := range c.config.Headers {
		httpReq.Header.Set(key, value)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, &ResponseError{StatusCode: resp.StatusCode, ContextTooLong: contextTooLong(resp)}
	}
	return resp, nil
}

func (c *Client) parseChatResponse(data []byte) (*ports.ChatResponse, error) {
	var decoded chatCompletionsResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, newProviderError("invalid_json", true, ErrInvalidJSON)
	}
	if decoded.Usage == nil {
		return nil, newProviderError("usage_missing", true, ErrUsageMissing)
	}
	if len(decoded.Choices) == 0 {
		return nil, newProviderError("invalid_response", true, ErrInvalidResponse)
	}
	message := decoded.Choices[0].Message
	content, reasoning := message.Content, message.reasoning()
	if reasoning == "" && !c.config.KeepThinkTags {
		if c.preopenedThink {
			content = "<think>" + content
		}
		reasoning, content = ports.SplitThinkTags(content)
	}
	return chatResponse(content, reasoning, message.ToolCalls, *decoded.Usage)
}

// chatResponse receives already separated content and reasoning. Parsing
// tags again could strip a literal block after an empty reasoning block.
func chatResponse(content, reasoning string, calls []chatToolCall, usage chatUsage) (*ports.ChatResponse, error) {
	result := &ports.ChatResponse{Content: content, Reasoning: reasoning}
	for _, call := range calls {
		if call.ID == "" || call.Function.Name == "" {
			return nil, newProviderError("tool_call_invalid", true, ErrInvalidResponse)
		}
		result.ToolCalls = append(result.ToolCalls, ports.ToolCall{
			ID:    call.ID,
			Name:  call.Function.Name,
			Input: json.RawMessage(call.Function.Arguments),
		})
	}
	result.Usage.InputTokens = usage.PromptTokens
	result.Usage.OutputTokens = usage.CompletionTokens
	if usage.CompletionTokensDetails != nil {
		result.Usage.ReasoningTokens = usage.CompletionTokensDetails.ReasoningTokens
	}
	return result, nil
}

// ProviderRequestSHA256 returns the digest of the exact JSON body Chat sends.
func (c *Client) ProviderRequestSHA256(req ports.ChatRequest) ([sha256.Size]byte, error) {
	payload, err := c.providerRequestPayload(req)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(payload), nil
}

func (c *Client) providerRequestPayload(req ports.ChatRequest) ([]byte, error) {
	return c.requestPayload(req, false)
}

func (c *Client) requestPayload(req ports.ChatRequest, stream bool) ([]byte, error) {
	maxTokens, err := normalizedMaxOutputTokens(req.MaxOutputTokens, c.limits.MaxOutputTokens)
	if err != nil {
		return nil, err
	}
	body := chatCompletionsRequest{
		Model:     c.config.Model,
		Messages:  buildMessages(req.Messages, c.config.SendReasoning),
		Tools:     buildTools(req.Tools),
		MaxTokens: maxTokens,

		ReasoningEffort: c.config.ReasoningEffort,
	}
	if stream {
		body.Stream = true
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, newProviderError("invalid_json", false, ErrInvalidJSON)
	}
	if c.limits.MaxRequestBytes > 0 && len(payload) > c.limits.MaxRequestBytes {
		return nil, newProviderError("request_too_large", false, ErrRequestTooLarge)
	}
	return payload, nil
}

func normalizedMaxOutputTokens(requested int, limit int) (int, error) {
	if requested < 0 {
		return 0, newProviderError("configuration_error", false, ErrInvalidConfig)
	}
	if limit > 0 && requested > limit {
		return 0, newProviderError("budget_exceeded", false, ErrMaxOutputTokensExceeded)
	}
	return requested, nil
}

func readResponseBody(resp *http.Response, maxResponseBytes int) ([]byte, error) {
	if maxResponseBytes <= 0 {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, newProviderError("invalid_response", true, ErrInvalidResponse)
		}
		return data, nil
	}
	if resp.ContentLength > int64(maxResponseBytes) {
		return nil, newProviderError("response_too_large", true, ErrResponseTooLarge)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxResponseBytes)+1))
	if err != nil {
		return nil, newProviderError("invalid_response", true, ErrInvalidResponse)
	}
	if len(data) > maxResponseBytes {
		return nil, newProviderError("response_too_large", true, ErrResponseTooLarge)
	}
	return data, nil
}

type chatCompletionsRequest struct {
	Model     string        `json:"model"`
	Messages  []chatMessage `json:"messages"`
	Tools     []chatTool    `json:"tools,omitempty"`
	MaxTokens int           `json:"max_tokens,omitempty"`
	// ReasoningEffort is omitted when empty.
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	Stream          bool           `json:"stream,omitempty"`
	StreamOptions   *streamOptions `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	ToolCalls        []chatToolCall `json:"tool_calls,omitempty"`
}

// MarshalJSON always sends content, even empty, except on an assistant
// message that only carries tool calls: OpenAI rejects a tool or user
// message without content, such as a tool result with an empty ForLLM.
func (m chatMessage) MarshalJSON() ([]byte, error) {
	wire := struct {
		Role             string         `json:"role"`
		Content          *string        `json:"content,omitempty"`
		ReasoningContent string         `json:"reasoning_content,omitempty"`
		ToolCallID       string         `json:"tool_call_id,omitempty"`
		ToolCalls        []chatToolCall `json:"tool_calls,omitempty"`
	}{Role: m.Role, ReasoningContent: m.ReasoningContent, ToolCallID: m.ToolCallID, ToolCalls: m.ToolCalls}
	if m.Content != "" || len(m.ToolCalls) == 0 {
		wire.Content = &m.Content
	}
	return json.Marshal(wire)
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatToolFunction `json:"function"`
}

type chatToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

type chatTool struct {
	Type     string           `json:"type"`
	Function chatToolMetadata `json:"function"`
}

type chatToolMetadata struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type chatCompletionsResponse struct {
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage"`
}

type chatChoice struct {
	Message chatResponseMessage `json:"message"`
}

type chatResponseMessage struct {
	Content string `json:"content"`
	// DeepSeek and vLLM's reasoning parsers use reasoning_content; some
	// OpenAI-compatible gateways use reasoning.
	ReasoningContent string         `json:"reasoning_content"`
	Reasoning        string         `json:"reasoning"`
	ToolCalls        []chatToolCall `json:"tool_calls"`
}

func (m chatResponseMessage) reasoning() string {
	if m.ReasoningContent != "" {
		return m.ReasoningContent
	}
	return m.Reasoning
}

type chatUsage struct {
	PromptTokens            int `json:"prompt_tokens"`
	CompletionTokens        int `json:"completion_tokens"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details,omitempty"`
}

func buildMessages(messages []ports.ChatMessage, sendReasoning bool) []chatMessage {
	converted := make([]chatMessage, 0, len(messages))
	for _, message := range messages {
		wire := chatMessage{
			Role:       message.Role,
			Content:    message.Content,
			ToolCallID: message.ToolCallID,
			ToolCalls:  buildMessageToolCalls(message.ToolCalls),
		}
		if sendReasoning && message.Role == "assistant" {
			wire.ReasoningContent = message.Reasoning
		}
		converted = append(converted, wire)
	}
	return converted
}

func buildMessageToolCalls(calls []ports.ToolCall) []chatToolCall {
	converted := make([]chatToolCall, 0, len(calls))
	for _, call := range calls {
		converted = append(converted, chatToolCall{
			ID:   call.ID,
			Type: "function",
			Function: chatToolFunction{
				Name:      call.Name,
				Arguments: string(call.Input),
			},
		})
	}
	return converted
}

func buildTools(specs []ports.ToolSpec) []chatTool {
	if len(specs) == 0 {
		return nil
	}
	converted := make([]chatTool, 0, len(specs))
	for _, spec := range specs {
		converted = append(converted, chatTool{
			Type: "function",
			Function: chatToolMetadata{
				Name:        spec.Name,
				Description: spec.Description,
				Parameters:  toolParameters(spec.Schema),
			},
		})
	}
	return converted
}

func toolParameters(schema ports.ToolSchema) json.RawMessage {
	if len(schema.JSONSchema) > 0 {
		return schema.JSONSchema
	}
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":true}`)
}

func chatCompletionsURL(baseURL string) (string, error) {
	trimmed := strings.TrimRight(baseURL, "/")
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid BaseURL %q", baseURL)
	}
	if strings.HasSuffix(parsed.Path, "/chat/completions") {
		return parsed.String(), nil
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/chat/completions"
	return parsed.String(), nil
}

func sameOrigin(left, right *url.URL) bool {
	if left == nil || right == nil {
		return false
	}
	return strings.EqualFold(left.Scheme, right.Scheme) && strings.EqualFold(left.Host, right.Host)
}
