package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ---------- Tool call assembly ----------

type pendingToolCall struct {
	id        string
	name      string
	arguments strings.Builder
}

type completedToolCall struct {
	id        string
	name      string
	arguments string
}

// toolCallCollector assembles OpenAI-style tool call deltas into complete calls.
type toolCallCollector struct {
	calls   map[int]*pendingToolCall
	order   []int
	usedIDs map[string]bool
}

func newToolCallCollector() *toolCallCollector {
	return &toolCallCollector{
		calls:   make(map[int]*pendingToolCall),
		usedIDs: make(map[string]bool),
	}
}

func (c *toolCallCollector) addDelta(delta chatToolCallDelta) {
	call := c.calls[delta.Index]
	if call == nil {
		call = &pendingToolCall{}
		c.calls[delta.Index] = call
		c.order = append(c.order, delta.Index)
	}
	if call.id == "" && delta.ID != "" {
		call.id = delta.ID
	}
	if call.name == "" && delta.Function.Name != "" {
		call.name = delta.Function.Name
	}
	if delta.Function.Arguments != "" {
		call.arguments.WriteString(delta.Function.Arguments)
	}
}

func (c *toolCallCollector) completed() []completedToolCall {
	calls := make([]completedToolCall, 0, len(c.order))
	for _, index := range c.order {
		call := c.calls[index]
		if call.name == "" {
			continue
		}
		calls = append(calls, completedToolCall{
			id:        newUniqueID(call.id, "toolu_", c.usedIDs),
			name:      call.name,
			arguments: call.arguments.String(),
		})
	}
	return calls
}

// ---------- Upstream SSE stream reading ----------

// streamHandler receives the normalized events of CodeBuddy's OpenAI-compatible
// SSE stream.
type streamHandler interface {
	onReasoning(text string) error
	onText(text string) error
	onToolCall(delta chatToolCallDelta) error
	onFinishReason(reason string) error
	onUsage(usage chatUsage) error
}

// translateUpstreamStream reads CodeBuddy's SSE stream and dispatches its
// OpenAI-style deltas to handler.
func translateUpstreamStream(body io.Reader, handler streamHandler) error {
	reader := bufio.NewReaderSize(body, 64*1024)
	for {
		line, readErr := reader.ReadString('\n')
		if line != "" {
			done, err := dispatchStreamLine(line, handler)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return fmt.Errorf("CodeBuddy stream read error: %w", readErr)
		}
	}
}

func dispatchStreamLine(line string, handler streamHandler) (done bool, err error) {
	line = strings.TrimRight(line, "\r\n")
	if line == "" || strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
		return false, nil
	}
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "" {
		return false, nil
	}
	if payload == "[DONE]" {
		return true, nil
	}
	var chunk chatCompletionChunk
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		return false, nil
	}
	if chunk.Error != nil && chunk.Error.Message != "" {
		return false, errors.New("CodeBuddy stream error: " + chunk.Error.Message)
	}
	if usage, ok := parseChatUsage(chunk.Usage); ok {
		if err := handler.onUsage(usage); err != nil {
			return false, err
		}
	}
	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			continue
		}
		delta := choice.Delta
		reasoning := delta.ReasoningContent
		if reasoning == "" {
			reasoning = delta.Reasoning
		}
		if reasoning != "" {
			if err := handler.onReasoning(reasoning); err != nil {
				return false, err
			}
		}
		if delta.Content != "" {
			if err := handler.onText(delta.Content); err != nil {
				return false, err
			}
		}
		for _, toolCallDelta := range delta.ToolCalls {
			if err := handler.onToolCall(toolCallDelta); err != nil {
				return false, err
			}
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			if err := handler.onFinishReason(*choice.FinishReason); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}

// ---------- Streaming translation (OpenAI SSE -> Anthropic SSE) ----------

var errStreamWriteFailed = errors.New("stream write failed")

// anthropicStreamWriter translates CodeBuddy's OpenAI SSE stream into Anthropic
// Messages SSE events.
type anthropicStreamWriter struct {
	response http.ResponseWriter
	flusher  http.Flusher
	model    string

	messageID    string
	contentIndex int // next content block index

	activeBlockType  string // "", "thinking", "text"
	activeBlockIndex int

	toolCalls    *toolCallCollector
	finishReason string
	usage        chatUsage

	writeFailed bool
}

// writeAnthropicStream relays CodeBuddy's OpenAI SSE stream to the client as
// Anthropic Messages SSE events.
func writeAnthropicStream(w http.ResponseWriter, body io.Reader, model string) {
	headers := w.Header()
	headers.Set("Content-Type", "text/event-stream; charset=utf-8")
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Connection", "keep-alive")
	headers.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	writer := &anthropicStreamWriter{
		response:  w,
		flusher:   flusher,
		model:     model,
		messageID: "msg_" + randomHex(12),
		toolCalls: newToolCallCollector(),
	}
	writer.run(body)
}

func (sw *anthropicStreamWriter) run(body io.Reader) {
	if err := sw.emitEvent("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            sw.messageID,
			"type":          "message",
			"role":          "assistant",
			"model":         sw.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	}); err != nil {
		return
	}
	if err := translateUpstreamStream(body, sw); err != nil {
		if sw.writeFailed {
			return
		}
		sw.emitError("api_error", err.Error())
		return
	}
	sw.finish()
}

func (sw *anthropicStreamWriter) onReasoning(text string) error {
	if err := sw.ensureBlock("thinking"); err != nil {
		return err
	}
	return sw.emitDelta(map[string]any{"type": "thinking_delta", "thinking": text})
}

func (sw *anthropicStreamWriter) onText(text string) error {
	if err := sw.ensureBlock("text"); err != nil {
		return err
	}
	return sw.emitDelta(map[string]any{"type": "text_delta", "text": text})
}

func (sw *anthropicStreamWriter) onToolCall(delta chatToolCallDelta) error {
	sw.toolCalls.addDelta(delta)
	return nil
}

func (sw *anthropicStreamWriter) onFinishReason(reason string) error {
	sw.finishReason = reason
	return nil
}

func (sw *anthropicStreamWriter) onUsage(usage chatUsage) error {
	sw.usage = usage
	return nil
}

func (sw *anthropicStreamWriter) ensureBlock(blockType string) error {
	if sw.activeBlockType == blockType {
		return nil
	}
	if err := sw.closeActiveBlock(); err != nil {
		return err
	}
	blockIndex := sw.contentIndex
	sw.contentIndex++
	sw.activeBlockType = blockType
	sw.activeBlockIndex = blockIndex

	contentBlock := map[string]any{"type": blockType}
	if blockType == "thinking" {
		contentBlock["thinking"] = ""
	} else {
		contentBlock["text"] = ""
	}
	return sw.emitEvent("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         blockIndex,
		"content_block": contentBlock,
	})
}

func (sw *anthropicStreamWriter) closeActiveBlock() error {
	if sw.activeBlockType == "" {
		return nil
	}
	blockIndex := sw.activeBlockIndex
	sw.activeBlockType = ""
	return sw.emitEvent("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": blockIndex,
	})
}

func (sw *anthropicStreamWriter) emitDelta(delta map[string]any) error {
	return sw.emitEvent("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": sw.activeBlockIndex,
		"delta": delta,
	})
}

func (sw *anthropicStreamWriter) finish() {
	if err := sw.closeActiveBlock(); err != nil {
		return
	}
	toolCalls := sw.toolCalls.completed()
	for _, call := range toolCalls {
		if err := sw.writeToolCall(call); err != nil {
			return
		}
	}
	if sw.contentIndex == 0 {
		// Always give the client at least one (empty) content block.
		if err := sw.writeEmptyTextBlock(); err != nil {
			return
		}
	}
	inputTokens, outputTokens, cacheReadTokens := convertUsage(sw.usage)
	usage := map[string]any{
		"input_tokens":  inputTokens,
		"output_tokens": outputTokens,
	}
	if cacheReadTokens > 0 {
		usage["cache_read_input_tokens"] = cacheReadTokens
	}
	if err := sw.emitEvent("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   anthropicStopReason(sw.finishReason, len(toolCalls) > 0),
			"stop_sequence": nil,
		},
		"usage": usage,
	}); err != nil {
		return
	}
	_ = sw.emitEvent("message_stop", map[string]any{"type": "message_stop"})
}

func (sw *anthropicStreamWriter) writeToolCall(call completedToolCall) error {
	blockIndex := sw.contentIndex
	sw.contentIndex++
	if err := sw.emitEvent("content_block_start", map[string]any{
		"type":  "content_block_start",
		"index": blockIndex,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    call.id,
			"name":  call.name,
			"input": map[string]any{},
		},
	}); err != nil {
		return err
	}
	if strings.TrimSpace(call.arguments) != "" {
		if err := sw.emitEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": blockIndex,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": call.arguments},
		}); err != nil {
			return err
		}
	}
	return sw.emitEvent("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": blockIndex,
	})
}

func (sw *anthropicStreamWriter) writeEmptyTextBlock() error {
	blockIndex := sw.contentIndex
	sw.contentIndex++
	if err := sw.emitEvent("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         blockIndex,
		"content_block": map[string]any{"type": "text", "text": ""},
	}); err != nil {
		return err
	}
	return sw.emitEvent("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": blockIndex,
	})
}

func (sw *anthropicStreamWriter) emitError(errorType, message string) {
	_ = sw.emitEvent("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errorType, "message": message},
	})
}

func (sw *anthropicStreamWriter) emitEvent(event string, payload any) error {
	if sw.writeFailed {
		return errStreamWriteFailed
	}
	data, err := json.Marshal(payload)
	if err != nil {
		sw.writeFailed = true
		return err
	}
	if _, err := fmt.Fprintf(sw.response, "event: %s\ndata: %s\n\n", event, data); err != nil {
		sw.writeFailed = true
		return err
	}
	if sw.flusher != nil {
		sw.flusher.Flush()
	}
	return nil
}

// ---------- Non-streaming aggregation ----------

// messageAccumulator collects an upstream stream into one Anthropic message.
type messageAccumulator struct {
	reasoning    strings.Builder
	text         strings.Builder
	toolCalls    *toolCallCollector
	finishReason string
	usage        chatUsage
}

func newMessageAccumulator() *messageAccumulator {
	return &messageAccumulator{toolCalls: newToolCallCollector()}
}

func (acc *messageAccumulator) onReasoning(text string) error {
	acc.reasoning.WriteString(text)
	return nil
}

func (acc *messageAccumulator) onText(text string) error {
	acc.text.WriteString(text)
	return nil
}

func (acc *messageAccumulator) onToolCall(delta chatToolCallDelta) error {
	acc.toolCalls.addDelta(delta)
	return nil
}

func (acc *messageAccumulator) onFinishReason(reason string) error {
	acc.finishReason = reason
	return nil
}

func (acc *messageAccumulator) onUsage(usage chatUsage) error {
	acc.usage = usage
	return nil
}

// accumulateAnthropicResponse reads CodeBuddy's OpenAI SSE stream and builds a
// single Anthropic Messages response for non-streaming clients.
func accumulateAnthropicResponse(body io.Reader, model string) (anthropicResponse, error) {
	accumulator := newMessageAccumulator()
	if err := translateUpstreamStream(body, accumulator); err != nil {
		return anthropicResponse{}, err
	}
	return accumulator.response(model), nil
}

func (acc *messageAccumulator) response(model string) anthropicResponse {
	response := anthropicResponse{
		ID:      "msg_" + randomHex(12),
		Type:    "message",
		Role:    "assistant",
		Model:   model,
		Content: []anthropicResponseBlock{},
	}
	if acc.reasoning.Len() > 0 {
		signature := ""
		response.Content = append(response.Content, anthropicResponseBlock{
			Type:      "thinking",
			Thinking:  acc.reasoning.String(),
			Signature: &signature,
		})
	}
	if acc.text.Len() > 0 {
		response.Content = append(response.Content, anthropicResponseBlock{
			Type: "text",
			Text: acc.text.String(),
		})
	}
	toolCalls := acc.toolCalls.completed()
	for _, call := range toolCalls {
		response.Content = append(response.Content, anthropicResponseBlock{
			Type:  "tool_use",
			ID:    call.id,
			Name:  call.name,
			Input: parseToolArguments(call.arguments),
		})
	}
	if len(response.Content) == 0 {
		response.Content = []anthropicResponseBlock{{Type: "text", Text: ""}}
	}
	response.StopReason = anthropicStopReason(acc.finishReason, len(toolCalls) > 0)
	inputTokens, outputTokens, cacheReadTokens := convertUsage(acc.usage)
	response.Usage = anthropicUsage{
		InputTokens:          inputTokens,
		OutputTokens:         outputTokens,
		CacheReadInputTokens: cacheReadTokens,
	}
	return response
}
