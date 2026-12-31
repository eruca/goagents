package openaiapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"strings"

	"github.com/eruca/goagents/goagent/ports"
)

var _ ports.StreamingLLMClient = (*Client)(nil)

// ChatStream sends a streaming chat completions request and calls onDelta with
// each piece of generated text as server-sent events arrive. It returns the
// complete response, including tool calls and usage, assembled from the
// stream. Limits.MaxResponseBytes bounds the whole stream. A server that
// ignores the stream flag and answers with JSON is handled as one delta.
//
// For templates opening <think> in the prompt, call WithPreopenedThink
// before streaming. Otherwise a lone </think> arriving after plain text
// was already delivered can only be recognized in the final response.
func (c *Client) ChatStream(ctx context.Context, req ports.ChatRequest, onDelta func(ports.ChatDelta) error) (*ports.ChatResponse, error) {
	payload, err := c.requestPayload(req, true)
	if err != nil {
		return nil, err
	}
	resp, err := c.post(ctx, payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "application/json" {
		data, err := readResponseBody(resp, c.limits.MaxResponseBytes)
		if err != nil {
			return nil, err
		}
		result, err := c.parseChatResponse(data)
		if err != nil {
			return nil, err
		}
		for _, delta := range ports.ResponseDeltas(result) {
			if err := onDelta(delta); err != nil {
				return nil, err
			}
		}
		return result, nil
	}

	var body io.Reader = resp.Body
	if c.limits.MaxResponseBytes > 0 {
		body = &boundedReader{reader: resp.Body, remaining: c.limits.MaxResponseBytes}
	}
	assembler := streamAssembler{splitTags: !c.config.KeepThinkTags}
	if assembler.splitTags && c.preopenedThink {
		assembler.think.state = thinkInside
	}
	if err := readServerSentEvents(body, func(data []byte) error {
		return assembler.add(data, onDelta)
	}); err != nil {
		// A cancelled request surfaces as a read error; report the cancellation.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	return assembler.response(onDelta)
}

// ProviderStreamRequestSHA256 returns the digest of the exact JSON body
// ChatStream sends.
func (c *Client) ProviderStreamRequestSHA256(req ports.ChatRequest) ([sha256.Size]byte, error) {
	payload, err := c.requestPayload(req, true)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(payload), nil
}

var errStreamDone = errors.New("stream done")

// maxStreamToolCalls bounds tool call indices so a malformed stream cannot
// force a large allocation. A gap in indices fails as an invalid tool call.
const maxStreamToolCalls = 128

// boundedReader fails with ErrResponseTooLarge once more than remaining bytes
// arrive, so an oversized stream is reported as such rather than as a
// truncated event.
type boundedReader struct {
	reader    io.Reader
	remaining int
}

func (r *boundedReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.remaining -= n
	if r.remaining < 0 {
		return 0, newProviderError("response_too_large", true, ErrResponseTooLarge)
	}
	return n, err
}

// readServerSentEvents calls handle with the data of each event until the
// stream ends or sends [DONE].
func readServerSentEvents(body io.Reader, handle func([]byte) error) error {
	reader := bufio.NewReader(body)
	var data bytes.Buffer
	dispatch := func() error {
		if data.Len() == 0 {
			return nil
		}
		event := bytes.TrimSuffix(data.Bytes(), []byte("\n"))
		defer data.Reset()
		if bytes.Equal(event, []byte("[DONE]")) {
			return errStreamDone
		}
		return handle(event)
	}
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimRight(line, "\r\n")
			switch {
			case len(line) == 0:
				if dispatchErr := dispatch(); dispatchErr != nil {
					return streamEnd(dispatchErr)
				}
			case bytes.HasPrefix(line, []byte("data:")):
				data.Write(bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" ")))
				data.WriteByte('\n')
			}
		}
		if errors.Is(err, io.EOF) {
			return streamEnd(dispatch())
		}
		var classified *providerError
		if errors.As(err, &classified) {
			return err
		}
		if err != nil {
			return newProviderError("invalid_response", true, ErrInvalidResponse)
		}
	}
}

func streamEnd(err error) error {
	if errors.Is(err, errStreamDone) {
		return nil
	}
	return err
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

// streamAssembler rebuilds the complete response from stream chunks: content
// is concatenated and tool calls are merged by index, since a call's ID and
// name arrive once and its arguments arrive in pieces.
type streamAssembler struct {
	content   strings.Builder
	reasoning strings.Builder
	toolCalls []chatToolCall
	usage     *chatUsage
	// splitTags routes a leading <think> block of the content to the
	// reasoning as it streams; see thinkSplitter.
	splitTags bool
	think     thinkSplitter
	// fieldReasoning records that the server sent reasoning in a dedicated
	// field, so the content is not searched for tags.
	fieldReasoning bool
}

func (a *streamAssembler) add(data []byte, onDelta func(ports.ChatDelta) error) error {
	var chunk streamChunk
	if err := json.Unmarshal(data, &chunk); err != nil {
		return newProviderError("invalid_json", true, ErrInvalidJSON)
	}
	if chunk.Usage != nil {
		a.usage = chunk.Usage
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	delta := chunk.Choices[0].Delta
	for _, call := range delta.ToolCalls {
		if call.Index < 0 || call.Index >= maxStreamToolCalls {
			return newProviderError("tool_call_invalid", true, ErrInvalidResponse)
		}
		for len(a.toolCalls) <= call.Index {
			a.toolCalls = append(a.toolCalls, chatToolCall{Type: "function"})
		}
		merged := &a.toolCalls[call.Index]
		if call.ID != "" {
			merged.ID = call.ID
		}
		if call.Function.Name != "" {
			merged.Function.Name = call.Function.Name
		}
		merged.Function.Arguments += call.Function.Arguments
		if call.ID == "" && call.Function.Name == "" && call.Function.Arguments == "" {
			continue
		}
		if err := onDelta(ports.ChatDelta{ToolCall: &ports.ToolCallDelta{
			Index: call.Index, ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments,
		}}); err != nil {
			return err
		}
	}
	if reasoning := delta.ReasoningContent + delta.Reasoning; reasoning != "" {
		if !a.fieldReasoning {
			// Release ambiguous text before switching to field-based routing.
			if err := a.flush(onDelta); err != nil {
				return err
			}
			a.fieldReasoning = true
		}
		if err := a.emit(onDelta, "", reasoning); err != nil {
			return err
		}
	}
	if delta.Content == "" {
		return nil
	}
	if !a.splitTags || a.fieldReasoning {
		return a.emit(onDelta, delta.Content, "")
	}
	content, reasoning := a.think.add(delta.Content)
	return a.emit(onDelta, content, reasoning)
}

func (a *streamAssembler) emit(onDelta func(ports.ChatDelta) error, content, reasoning string) error {
	a.reasoning.WriteString(reasoning)
	a.content.WriteString(content)
	if reasoning != "" {
		if err := onDelta(ports.ChatDelta{Reasoning: reasoning}); err != nil {
			return err
		}
	}
	if content != "" {
		return onDelta(ports.ChatDelta{Content: content})
	}
	return nil
}

func (a *streamAssembler) flush(onDelta func(ports.ChatDelta) error) error {
	content, reasoning := a.think.flush()
	return a.emit(onDelta, content, reasoning)
}

func (a *streamAssembler) response(onDelta func(ports.ChatDelta) error) (*ports.ChatResponse, error) {
	if err := a.flush(onDelta); err != nil {
		return nil, err
	}
	if a.usage == nil {
		return nil, newProviderError("usage_missing", true, ErrUsageMissing)
	}
	content, reasoning := a.content.String(), a.reasoning.String()
	if a.think.state == thinkPlain && !a.fieldReasoning {
		// A template-opened block may have ended after the first plain
		// delta. Keep the final response correct even in automatic mode.
		reasoning, content = ports.SplitThinkTags(content)
	}
	return chatResponse(content, reasoning, a.toolCalls, *a.usage)
}

const (
	thinkDeciding = iota
	thinkInside
	thinkAnswer
	thinkPlain
)

// thinkSplitter separates a leading <think>...</think> block from streamed
// content, holding back only what could still be part of a tag.
type thinkSplitter struct {
	state   int
	pending string
	// answerStarted records that answer text was emitted, so only the
	// whitespace right after the closing tag is dropped.
	answerStarted bool
}

func (s *thinkSplitter) add(text string) (content, reasoning string) {
	s.pending += text
	for {
		switch s.state {
		case thinkDeciding:
			trimmed := strings.TrimLeft(s.pending, " \t\r\n")
			if strings.HasPrefix(trimmed, "<think>") {
				s.state, s.pending = thinkInside, trimmed[len("<think>"):]
				continue
			}
			// A lone closing tag is unambiguous until the first plain
			// delta has left the splitter.
			if end := strings.Index(s.pending, "</think>"); end >= 0 && !strings.Contains(s.pending[:end], "<think>") {
				s.state = thinkInside
				continue
			}
			if strings.HasPrefix("<think>", trimmed) || strings.HasPrefix("</think>", trimmed) {
				return "", "" // could still become the tag
			}
			s.state = thinkPlain
			s.answerStarted = true
			content, s.pending = s.pending, ""
			return content, ""
		case thinkInside:
			if end := strings.Index(s.pending, "</think>"); end >= 0 {
				reasoning = s.pending[:end]
				s.state, s.pending = thinkAnswer, s.pending[end+len("</think>"):]
				more, _ := s.add("")
				return more, reasoning
			}
			hold := partialSuffix(s.pending, "</think>")
			reasoning, s.pending = s.pending[:len(s.pending)-hold], s.pending[len(s.pending)-hold:]
			return "", reasoning
		default:
			if !s.answerStarted {
				s.pending = strings.TrimLeft(s.pending, " \t\r\n")
				if s.pending == "" {
					return "", ""
				}
				s.answerStarted = true
			}
			content, s.pending = s.pending, ""
			return content, ""
		}
	}
}

// flush returns what is held back when the stream ends.
func (s *thinkSplitter) flush() (content, reasoning string) {
	pending := s.pending
	s.pending = ""
	switch s.state {
	case thinkInside:
		return "", pending
	case thinkAnswer:
		if !s.answerStarted {
			pending = strings.TrimLeft(pending, " \t\r\n")
		}
		return pending, ""
	default:
		return pending, ""
	}
}

// partialSuffix is the length of the longest suffix of text that is a proper
// prefix of tag.
func partialSuffix(text, tag string) int {
	for n := min(len(tag)-1, len(text)); n > 0; n-- {
		if strings.HasSuffix(text, tag[:n]) {
			return n
		}
	}
	return 0
}
