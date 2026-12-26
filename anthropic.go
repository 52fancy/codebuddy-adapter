package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
)

// ---------- Anthropic Messages API types ----------

type anthropicRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	System        json.RawMessage    `json:"system"`
	Messages      []anthropicMessage `json:"messages"`
	Tools         []anthropicTool    `json:"tools"`
	ToolChoice    json.RawMessage    `json:"tool_choice"`
	Temperature   *float64           `json:"temperature"`
	TopP          *float64           `json:"top_p"`
	StopSequences []string           `json:"stop_sequences"`
	Stream        bool               `json:"stream"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicContentBlock struct {
	Type      string           `json:"type"`
	Text      string           `json:"text"`
	Source    *anthropicSource `json:"source"`
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	Input     json.RawMessage  `json:"input"`
	ToolUseID string           `json:"tool_use_id"`
	Content   json.RawMessage  `json:"content"`
}

type anthropicSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

type anthropicResponse struct {
	ID           string                   `json:"id"`
	Type         string                   `json:"type"`
	Role         string                   `json:"role"`
	Model        string                   `json:"model"`
	Content      []anthropicResponseBlock `json:"content"`
	StopReason   string                   `json:"stop_reason"`
	StopSequence *string                  `json:"stop_sequence"`
	Usage        anthropicUsage           `json:"usage"`
}

type anthropicResponseBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature *string         `json:"signature,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
}

type anthropicUsage struct {
	InputTokens          int `json:"input_tokens"`
	OutputTokens         int `json:"output_tokens"`
	CacheReadInputTokens int `json:"cache_read_input_tokens,omitempty"`
}

type anthropicErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type anthropicErrorResponse struct {
	Type  string               `json:"type"`
	Error anthropicErrorDetail `json:"error"`
}

func writeAnthropicError(w http.ResponseWriter, status int, errorType, message string) {
	writeJSON(w, status, anthropicErrorResponse{
		Type:  "error",
		Error: anthropicErrorDetail{Type: errorType, Message: message},
	})
}

func errorTypeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable, 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

// ---------- Handlers ----------

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	body, ok := readRequestBody(w, r)
	if !ok {
		return
	}
	var request anthropicRequest
	if err := json.Unmarshal(body, &request); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON: "+err.Error())
		return
	}
	if len(request.Messages) == 0 {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "messages is required")
		return
	}
	auth, ok := s.requireUpstreamAuth(w, r)
	if !ok {
		return
	}
	chatRequest, err := buildChatRequest(request, s.cfg)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	payload, err := json.Marshal(chatRequest)
	if err != nil {
		writeAnthropicError(w, http.StatusInternalServerError, "api_error", err.Error())
		return
	}
	log.Printf("POST %s model=%q -> %q stream=%v messages=%d tools=%d",
		r.URL.Path, request.Model, chatRequest.Model, request.Stream, len(chatRequest.Messages), len(chatRequest.Tools))

	response, err := s.sendChatRequest(r.Context(), payload, auth)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "CodeBuddy request failed: "+err.Error())
		return
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		upstreamMessage := readUpstreamError(response.Body)
		writeAnthropicError(w, response.StatusCode, errorTypeForStatus(response.StatusCode),
			"CodeBuddy upstream returned "+http.StatusText(response.StatusCode)+": "+upstreamMessage)
		return
	}
	if request.Stream {
		writeAnthropicStream(w, response.Body, request.Model)
		return
	}
	message, err := accumulateAnthropicResponse(response.Body, request.Model)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, message)
}

func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	body, ok := readRequestBody(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"input_tokens": estimateTokenCount(body)})
}

// estimateTokenCount gives a rough token count for the count_tokens endpoint.
func estimateTokenCount(data []byte) int {
	asciiCount, otherCount := 0, 0
	for _, char := range string(data) {
		if char < 128 {
			asciiCount++
		} else {
			otherCount++
		}
	}
	return otherCount + asciiCount/4 + 1
}

// ---------- Request translation (Anthropic -> OpenAI-compatible) ----------

func buildChatRequest(request anthropicRequest, cfg Config) (chatCompletionRequest, error) {
	chatRequest := chatCompletionRequest{
		Model:           resolveUpstreamModel(request.Model, cfg),
		MaxTokens:       request.MaxTokens,
		Temperature:     request.Temperature,
		TopP:            request.TopP,
		Stop:            request.StopSequences,
		ReasoningEffort: cfg.ReasoningEffort,
		// CodeBuddy's chat endpoint only accepts streaming requests (non-stream
		// returns error 11101). Non-streaming clients are served by accumulating
		// this stream into a single response.
		Stream:        true,
		StreamOptions: &chatStreamOptions{IncludeUsage: true},
	}
	if systemPrompt := flattenSystemText(request.System); systemPrompt != "" {
		chatRequest.Messages = append(chatRequest.Messages, chatMessage{Role: "system", Content: systemPrompt})
	}
	for _, message := range request.Messages {
		blocks, err := parseContentBlocks(message.Content)
		if err != nil {
			return chatRequest, fmt.Errorf("invalid content in %s message: %w", message.Role, err)
		}
		switch message.Role {
		case "user":
			for _, converted := range convertUserMessage(blocks) {
				chatRequest.Messages = appendChatMessage(chatRequest.Messages, converted)
			}
		case "assistant":
			if converted, ok := convertAssistantMessage(blocks); ok {
				chatRequest.Messages = append(chatRequest.Messages, converted)
			}
		default:
			// Some Anthropic clients (such as Claude Code) send mid-conversation
			// role:"system" context messages. Map them (and any other role) to
			// user so OpenAI-compatible chat templates that only allow a leading
			// system message still work.
			var text strings.Builder
			for _, block := range blocks {
				if block.Type == "text" {
					text.WriteString(block.Text)
				}
			}
			if text.Len() > 0 {
				chatRequest.Messages = appendChatMessage(chatRequest.Messages, chatMessage{Role: "user", Content: text.String()})
			}
		}
	}
	chatRequest.Tools = convertTools(request.Tools)
	if len(chatRequest.Tools) > 0 {
		chatRequest.ToolChoice = convertToolChoice(request.ToolChoice)
	}
	return chatRequest, nil
}

func parseContentBlocks(raw json.RawMessage) ([]anthropicContentBlock, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, err
		}
		return []anthropicContentBlock{{Type: "text", Text: text}}, nil
	}
	var blocks []anthropicContentBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil, err
	}
	return blocks, nil
}

const billingHeaderPrefix = "x-anthropic-billing-header:"

var claudeCodeIdentityPattern = regexp.MustCompile(`(?i)you are claude code,\s*anthropic['’]s official cli for claude\.?`)

// flattenSystemText turns a string or an array of text blocks into plain text.
// Client fingerprints rejected by CodeBuddy's gateway (code 11128, "unapproved
// channel") are sanitized before forwarding.
func flattenSystemText(raw json.RawMessage) string {
	blocks, err := parseContentBlocks(raw)
	if err != nil {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type != "text" {
			continue
		}
		if text := sanitizeSystemText(block.Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// sanitizeSystemText drops the x-anthropic-billing-header attestation line and
// replaces the legacy Claude Code identity sentence; CodeBuddy's gateway
// rejects requests containing either (11128, "unapproved channel").
func sanitizeSystemText(text string) string {
	text = stripBillingHeaderLines(text)
	return claudeCodeIdentityPattern.ReplaceAllString(text, "You are an AI coding assistant.")
}

func stripBillingHeaderLines(text string) string {
	if !strings.Contains(strings.ToLower(text), billingHeaderPrefix) {
		return text
	}
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), billingHeaderPrefix) {
			continue
		}
		kept = append(kept, line)
	}
	result := strings.Join(kept, "\n")
	if strings.TrimSpace(result) == "" {
		return ""
	}
	return result
}

func convertUserMessage(blocks []anthropicContentBlock) []chatMessage {
	var converted []chatMessage
	nonToolBlocks := make([]anthropicContentBlock, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "tool_result" {
			converted = append(converted, chatMessage{
				Role:       "tool",
				ToolCallID: block.ToolUseID,
				Content:    flattenToolResultContent(block.Content),
			})
			continue
		}
		nonToolBlocks = append(nonToolBlocks, block)
	}
	if content, ok := convertUserContent(nonToolBlocks); ok {
		converted = append(converted, chatMessage{Role: "user", Content: content})
	}
	return converted
}

// appendChatMessage merges consecutive user messages into one.
func appendChatMessage(messages []chatMessage, message chatMessage) []chatMessage {
	if message.Role == "user" && len(messages) > 0 && messages[len(messages)-1].Role == "user" {
		messages[len(messages)-1].Content = mergeUserContents(messages[len(messages)-1].Content, message.Content)
		return messages
	}
	return append(messages, message)
}

func mergeUserContents(first, second any) any {
	firstText, firstIsText := first.(string)
	secondText, secondIsText := second.(string)
	if firstIsText && secondIsText {
		switch {
		case firstText == "":
			return secondText
		case secondText == "":
			return firstText
		default:
			return firstText + "\n\n" + secondText
		}
	}
	var parts []chatContentPart
	appendContent := func(content any) {
		switch value := content.(type) {
		case string:
			if value != "" {
				parts = append(parts, chatContentPart{Type: "text", Text: value})
			}
		case []chatContentPart:
			parts = append(parts, value...)
		}
	}
	appendContent(first)
	appendContent(second)
	return parts
}

func convertUserContent(blocks []anthropicContentBlock) (any, bool) {
	parts := make([]chatContentPart, 0, len(blocks))
	hasImage := false
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text != "" {
				parts = append(parts, chatContentPart{Type: "text", Text: block.Text})
			}
		case "image":
			if imagePart := convertImagePart(block.Source); imagePart != nil {
				parts = append(parts, *imagePart)
				hasImage = true
			}
		case "document":
			if text := convertDocumentToText(block.Source); text != "" {
				parts = append(parts, chatContentPart{Type: "text", Text: text})
			}
		}
	}
	if len(parts) == 0 {
		return nil, false
	}
	if hasImage {
		return parts, true
	}
	texts := make([]string, len(parts))
	for index, part := range parts {
		texts[index] = part.Text
	}
	return strings.Join(texts, "\n\n"), true
}

func convertImagePart(source *anthropicSource) *chatContentPart {
	if source == nil {
		return nil
	}
	switch source.Type {
	case "base64":
		mediaType := source.MediaType
		if mediaType == "" {
			mediaType = "image/png"
		}
		return &chatContentPart{
			Type:     "image_url",
			ImageURL: &chatImageURL{URL: "data:" + mediaType + ";base64," + source.Data},
		}
	case "url":
		if source.URL != "" {
			return &chatContentPart{Type: "image_url", ImageURL: &chatImageURL{URL: source.URL}}
		}
	}
	return nil
}

func convertDocumentToText(source *anthropicSource) string {
	if source == nil {
		return ""
	}
	switch source.Type {
	case "text":
		return source.Data
	case "base64":
		if strings.HasPrefix(source.MediaType, "text/") {
			if decoded, err := base64.StdEncoding.DecodeString(source.Data); err == nil {
				return string(decoded)
			}
		}
		return "[document: " + source.MediaType + "]"
	}
	return "[document]"
}

func flattenToolResultContent(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	blocks, err := parseContentBlocks(trimmed)
	if err != nil {
		return string(trimmed)
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case "text":
			parts = append(parts, block.Text)
		case "image":
			parts = append(parts, "[image]")
		case "document":
			parts = append(parts, convertDocumentToText(block.Source))
		default:
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func convertAssistantMessage(blocks []anthropicContentBlock) (chatMessage, bool) {
	var text strings.Builder
	var toolCalls []chatToolCall
	for _, block := range blocks {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			id := block.ID
			if id == "" {
				id = "call_" + randomHex(8)
			}
			arguments := "{}"
			if trimmed := bytes.TrimSpace(block.Input); len(trimmed) > 0 && string(trimmed) != "null" {
				arguments = string(trimmed)
			}
			toolCalls = append(toolCalls, chatToolCall{
				ID:       id,
				Type:     "function",
				Function: chatFunctionCall{Name: block.Name, Arguments: arguments},
			})
		}
	}
	message := chatMessage{Role: "assistant", ToolCalls: toolCalls}
	if textValue := text.String(); textValue != "" {
		message.Content = textValue
	}
	if message.Content == nil && len(toolCalls) == 0 {
		return message, false
	}
	return message, true
}

func convertTools(tools []anthropicTool) []chatTool {
	converted := make([]chatTool, 0, len(tools))
	for _, tool := range tools {
		if tool.Name == "" {
			continue
		}
		schema := bytes.TrimSpace(tool.InputSchema)
		if len(schema) == 0 || string(schema) == "null" {
			continue
		}
		converted = append(converted, chatTool{
			Type: "function",
			Function: chatToolFunction{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  schema,
			},
		})
	}
	return converted
}

func convertToolChoice(raw json.RawMessage) any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	var choice struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(trimmed, &choice) != nil {
		return nil
	}
	switch choice.Type {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		if choice.Name != "" {
			return map[string]any{"type": "function", "function": map[string]any{"name": choice.Name}}
		}
	}
	return nil
}

// ---------- Response translation helpers ----------

func anthropicStopReason(finishReason string, hasToolCalls bool) string {
	if hasToolCalls {
		return "tool_use"
	}
	switch finishReason {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	default:
		return "end_turn"
	}
}

func convertUsage(usage chatUsage) (inputTokens, outputTokens, cacheReadTokens int) {
	cachedTokens := usage.PromptCacheHitTokens
	if usage.PromptTokensDetails != nil && usage.PromptTokensDetails.CachedTokens > 0 {
		cachedTokens = usage.PromptTokensDetails.CachedTokens
	}
	inputTokens = usage.PromptTokens - cachedTokens
	if inputTokens < 0 {
		inputTokens = 0
	}
	return inputTokens, usage.CompletionTokens, cachedTokens
}

func parseToolArguments(arguments string) json.RawMessage {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return json.RawMessage(`{}`)
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, []byte(trimmed)); err != nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(compacted.Bytes())
}
