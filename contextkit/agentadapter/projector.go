// Package agentadapter connects a contextkit Compressor to goagent as an
// agentcore.ContextProjector, so a run's model requests use a compressed view
// of its messages.
//
// goagent projects the whole run before every model call. The projector
// remembers recent compressions by a hash of the messages they covered; when
// a run's messages extend a remembered prefix, it compresses that earlier
// projection plus the new messages, so a Summarizer folds in only the newly
// dropped messages instead of summarizing the run again on every call.
package agentadapter

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"

	"github.com/eruca/goagents/contextkit"
	"github.com/eruca/goagents/contextkit/window"
	"github.com/eruca/goagents/goagent/agentcore"
	"github.com/eruca/goagents/goagent/ports"
)

const (
	defaultCacheSize = 32
	// systemPromptKey marks the compiled system prompt the projector adds
	// for compression only: it counts against the budget and is removed
	// again, because goagent adds the prompt to the model call itself.
	systemPromptKey = "contextkit/agentadapter.system_prompt"
	// notesKey marks the pinned notes message, which is projected every
	// call from the Notes store rather than remembered with a compression.
	notesKey = "contextkit/agentadapter.notes"
	// overflowShrink is the share of a rejected request's size the projector
	// aims for after the provider reports a context window overflow.
	overflowShrink = 0.7
	// maxOverflowLimits bounds the conversations whose learned limit is kept.
	maxOverflowLimits = 1000
)

// Config configures a Projector.
type Config struct {
	// Compressor builds the model-facing view. Required.
	Compressor contextkit.Compressor
	// Next, when set, projects the compressed messages further, for example
	// memorykit's projector inserting recalled memory. Compressing first
	// keeps recalled memory out of the summaries.
	Next agentcore.ContextProjector
	// UseAgentBudget compresses to the run's agentcore.Budget.MaxInputTokens
	// when it is set, instead of the compressor's own budget. The compressor
	// then needs a token counter.
	//
	// Either budget covers the compiled system prompt (the request's
	// SystemPrompt), which is counted and then left out of the projection
	// because goagent adds it to the model call. Tool schemas and anything
	// Next adds, such as recalled memory, are not counted.
	UseAgentBudget bool
	// OnCompress, when set, receives every compression result, for example
	// to keep deep-mode Collapses. It must not modify the result.
	OnCompress func(context.Context, *contextkit.Result)
	// CacheSize bounds the remembered compressions; zero means 32.
	CacheSize int
	// Scope, when set, names the conversation a request belongs to from its
	// run metadata, for example a session or workflow ID. Compression then
	// runs with that archive scope (contextkit.WithArchiveScope), so an
	// Archive set as the compressor's Offload keeps each conversation's
	// removed content apart. Use the same function for ContextTools.
	// A non-empty scope also shares learned overflow limits, so include
	// tenant, conversation and model window in its identity.
	Scope func(metadata map[string]any) string
	// Notes, when set with Scope, pins the conversation's notes to the top
	// of every projection as a system message, counted against the budget
	// and never dropped. Use the same store for ContextTools.
	Notes *Notes
}

// Projector is an agentcore.ContextProjector backed by a contextkit
// Compressor. It is safe for concurrent use.
type Projector struct {
	cfg Config

	mu      sync.Mutex
	order   *list.List
	entries map[[sha256.Size]byte]*list.Element
	// limits holds the character limit learned from overflows per scope;
	// limitOrder evicts the oldest when there are too many.
	limits     map[string]int
	limitOrder []string
}

type cacheEntry struct {
	key       [sha256.Size]byte
	projected []contextkit.Message
}

// NewProjector validates cfg and returns a Projector.
func NewProjector(cfg Config) (*Projector, error) {
	if cfg.Compressor == nil {
		return nil, errors.New("contextkit/agentadapter: Compressor is required")
	}
	if cfg.CacheSize <= 0 {
		cfg.CacheSize = defaultCacheSize
	}
	return &Projector{cfg: cfg, order: list.New(), entries: map[[sha256.Size]byte]*list.Element{}, limits: map[string]int{}}, nil
}

// Project compresses the run's messages and hands the result to Next.
//
// When the request reports a context overflow (agentcore.ContextOverflow),
// the projector compresses to 70% of the rejected request's characters and
// remembers the limit only for a non-empty Scope. Without one, the limit
// applies to this retry alone.
func (p *Projector) Project(ctx context.Context, req agentcore.ContextProjectionRequest) (*agentcore.ContextProjectionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	budget := contextkit.Budget{}
	if p.cfg.UseAgentBudget && req.Budget.MaxInputTokens > 0 {
		budget.MaxTokens = req.Budget.MaxInputTokens
	}
	messages := ToContextKit(req.Messages)
	scope := ""
	if p.cfg.Scope != nil {
		scope = p.cfg.Scope(req.Metadata)
		ctx = contextkit.WithArchiveScope(ctx, scope)
	}
	if req.Overflow != nil && req.Overflow.RejectedChars > 0 {
		limit := max(1, int(float64(req.Overflow.RejectedChars)*overflowShrink))
		budget.MaxChars = p.learnLimit(scope, limit)
	} else if scope != "" {
		budget.MaxChars = p.limit(scope)
	}
	// A request budget replaces the compressor's whole budget. Retain
	// stricter limits when the compressor exposes them.
	if budget.MaxChars > 0 {
		if source, ok := p.cfg.Compressor.(interface{ Budget() contextkit.Budget }); ok {
			configured := source.Budget()
			if configured.MaxChars > 0 {
				budget.MaxChars = min(budget.MaxChars, configured.MaxChars)
			}
			if configured.MaxTokens > 0 && (budget.MaxTokens == 0 || configured.MaxTokens < budget.MaxTokens) {
				budget.MaxTokens = configured.MaxTokens
			}
		}
	}
	prefixes := prefixHashes(budget, scope, req.SystemPrompt, messages)

	input, reused := messages, 0
	if cached, length := p.lookup(prefixes); length > 0 {
		input = append(cached, cloneMessages(messages[length:])...)
		reused = length
	}
	if p.cfg.Notes != nil && scope != "" {
		if notes := p.cfg.Notes.List(scope); len(notes) > 0 {
			pinned := contextkit.Message{
				Role: contextkit.RoleSystem, Content: renderNotes(notes),
				Metadata: map[string]any{notesKey: true},
			}
			input = append([]contextkit.Message{pinned}, input...)
		}
	}
	if req.SystemPrompt != "" {
		prompt := contextkit.Message{
			Role: contextkit.RoleSystem, Content: req.SystemPrompt,
			Metadata: map[string]any{systemPromptKey: true},
		}
		input = append([]contextkit.Message{prompt}, input...)
	}
	metadata := cloneMetadata(req.Metadata)
	delete(metadata, "contextkit.overflow_limit")
	delete(metadata, "contextkit.offload_failures")
	result, err := p.cfg.Compressor.Compress(ctx, contextkit.Request{
		Messages: input,
		Budget:   budget,
		Metadata: cloneMetadata(metadata),
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, errors.New("contextkit/agentadapter: compressor returned no result")
	}
	result.Messages = without(result.Messages, systemPromptKey)
	offloadFailures, _ := result.Metadata["contextkit.offload_failures"].(int)
	// A shortened projection without its archive reference would prevent
	// the next request from retrying the original message.
	if offloadFailures == 0 {
		p.store(prefixes[len(messages)], without(result.Messages, notesKey))
	}
	if p.cfg.OnCompress != nil {
		p.cfg.OnCompress(ctx, result)
	}

	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["contextkit.dropped"] = result.Dropped
	metadata["contextkit.over_budget"] = result.OverBudget
	metadata["contextkit.reused_messages"] = reused
	if offloadFailures > 0 {
		metadata["contextkit.offload_failures"] = offloadFailures
	}
	if budget.MaxChars > 0 {
		metadata["contextkit.overflow_limit"] = budget.MaxChars
	}
	projected := FromContextKit(result.Messages)
	if p.cfg.Next == nil {
		return &agentcore.ContextProjectionResult{Messages: projected, Metadata: metadata}, nil
	}
	next, err := p.cfg.Next.Project(ctx, agentcore.ContextProjectionRequest{
		Messages: projected, Budget: req.Budget, Metadata: metadata, SystemPrompt: req.SystemPrompt,
	})
	if err != nil || next == nil {
		return next, err
	}
	merged := cloneMetadata(next.Metadata)
	if merged == nil {
		merged = map[string]any{}
	}
	for key, value := range metadata {
		if _, exists := merged[key]; !exists {
			merged[key] = value
		}
	}
	return &agentcore.ContextProjectionResult{Messages: next.Messages, Metadata: merged}, nil
}

// learnLimit returns the effective retry limit. Empty scopes are never shared.
func (p *Projector) learnLimit(scope string, limit int) int {
	if scope == "" || limit <= 0 {
		return limit
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	current, known := p.limits[scope]
	if known && current <= limit {
		return current
	}
	if !known {
		p.limitOrder = append(p.limitOrder, scope)
		if len(p.limitOrder) > maxOverflowLimits {
			delete(p.limits, p.limitOrder[0])
			p.limitOrder = p.limitOrder[1:]
		}
	}
	p.limits[scope] = limit
	return limit
}

func (p *Projector) limit(scope string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limits[scope]
}

// lookup returns a copy of the projection remembered for the longest prefix
// of the messages, and that prefix's length.
func (p *Projector) lookup(prefixes [][sha256.Size]byte) ([]contextkit.Message, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for length := len(prefixes) - 1; length > 0; length-- {
		if element, ok := p.entries[prefixes[length]]; ok {
			p.order.MoveToFront(element)
			return cloneMessages(element.Value.(*cacheEntry).projected), length
		}
	}
	return nil, 0
}

func (p *Projector) store(key [sha256.Size]byte, projected []contextkit.Message) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if element, ok := p.entries[key]; ok {
		element.Value.(*cacheEntry).projected = cloneMessages(projected)
		p.order.MoveToFront(element)
		return
	}
	p.entries[key] = p.order.PushFront(&cacheEntry{key: key, projected: cloneMessages(projected)})
	for p.order.Len() > p.cfg.CacheSize {
		oldest := p.order.Back()
		p.order.Remove(oldest)
		delete(p.entries, oldest.Value.(*cacheEntry).key)
	}
}

func without(messages []contextkit.Message, key string) []contextkit.Message {
	out := messages[:0:0]
	for _, msg := range messages {
		if marked, _ := msg.Metadata[key].(bool); !marked {
			out = append(out, msg)
		}
	}
	return out
}

// prefixHashes returns, for each n from 0 to len(messages), a hash of the
// budget, scope, system prompt, and the first n messages.
func prefixHashes(budget contextkit.Budget, scope, systemPrompt string, messages []contextkit.Message) [][sha256.Size]byte {
	hashes := make([][sha256.Size]byte, len(messages)+1)
	seed := sha256.New()
	writeInt(seed, budget.MaxChars)
	writeInt(seed, budget.MaxTokens)
	writeString(seed, scope)
	writeString(seed, systemPrompt)
	copy(hashes[0][:], seed.Sum(nil))
	for index, msg := range messages {
		h := sha256.New()
		h.Write(hashes[index][:])
		writeString(h, string(msg.Role))
		writeString(h, msg.Content)
		writeString(h, msg.Reasoning)
		writeString(h, msg.ToolCallID)
		writeInt(h, len(msg.ToolCalls))
		for _, call := range msg.ToolCalls {
			writeString(h, call.ID)
			writeString(h, call.Name)
			writeString(h, call.Arguments)
		}
		copy(hashes[index+1][:], h.Sum(nil))
	}
	return hashes
}

type hashWriter interface{ Write([]byte) (int, error) }

func writeInt(h hashWriter, value int) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(value))
	_, _ = h.Write(buf[:])
}

func writeString(h hashWriter, value string) {
	writeInt(h, len(value))
	_, _ = h.Write([]byte(value))
}

// ToContextKit maps goagent messages to contextkit messages, keeping tool
// calls and naming each tool reply after the call it answers.
func ToContextKit(messages []agentcore.Message) []contextkit.Message {
	toolNames := map[string]string{}
	out := make([]contextkit.Message, 0, len(messages))
	for _, msg := range messages {
		converted := contextkit.Message{
			Role:       contextkit.Role(msg.Role),
			Content:    msg.Content,
			ToolCallID: msg.ToolCallID,
			Reasoning:  msg.Reasoning,
		}
		if converted.Role == contextkit.RoleTool {
			converted.ToolName = toolNames[msg.ToolCallID]
			if converted.ToolName == ContextReadTool || converted.ToolName == ContextSearchTool {
				converted.Metadata = map[string]any{window.ReadBackKey: true}
			}
		}
		for _, call := range msg.ToolCalls {
			if call.ID != "" {
				toolNames[call.ID] = call.Name
			}
			converted.ToolCalls = append(converted.ToolCalls, contextkit.ToolCall{
				ID: call.ID, Name: call.Name, Arguments: string(call.Input),
			})
		}
		out = append(out, converted)
	}
	return out
}

// FromContextKit maps contextkit messages back to goagent messages.
func FromContextKit(messages []contextkit.Message) []agentcore.Message {
	out := make([]agentcore.Message, 0, len(messages))
	for _, msg := range messages {
		converted := agentcore.Message{
			Role:       string(msg.Role),
			Content:    msg.Content,
			ToolCallID: msg.ToolCallID,
			Reasoning:  msg.Reasoning,
		}
		for _, call := range msg.ToolCalls {
			var input json.RawMessage
			if call.Arguments != "" {
				input = json.RawMessage(call.Arguments)
			}
			converted.ToolCalls = append(converted.ToolCalls, ports.ToolCall{ID: call.ID, Name: call.Name, Input: input})
		}
		out = append(out, converted)
	}
	return out
}

func cloneMessages(messages []contextkit.Message) []contextkit.Message {
	out := make([]contextkit.Message, len(messages))
	for index, msg := range messages {
		msg.ToolCalls = append([]contextkit.ToolCall(nil), msg.ToolCalls...)
		msg.Images = append([]contextkit.Image(nil), msg.Images...)
		msg.Metadata = cloneMetadata(msg.Metadata)
		out[index] = msg
	}
	return out
}

func cloneMetadata(metadata map[string]any) map[string]any {
	if len(metadata) == 0 {
		return nil
	}
	copied := make(map[string]any, len(metadata))
	for key, value := range metadata {
		copied[key] = value
	}
	return copied
}
