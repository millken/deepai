package llm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/millken/deepai/pkg/models"
	"google.golang.org/genai"
)

// GeminiProvider implements LLMProvider using the official
// google.golang.org/genai SDK against the Gemini API backend.
type GeminiProvider struct {
	provider string
	client   *genai.Client
}

// NewGeminiProvider creates a new Gemini-backed LLMProvider.
func NewGeminiProvider(apiKey, baseURL string, httpClient *http.Client) (*GeminiProvider, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("gemini: api key is required")
	}
	// Backend is pinned so a stray GOOGLE_GENAI_USE_VERTEXAI in the user's
	// environment cannot silently route requests to a backend whose auth,
	// URL and model naming all differ.
	cc := &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	}
	if baseURL != "" {
		cc.HTTPOptions.BaseURL = baseURL
	}
	if httpClient != nil {
		cc.HTTPClient = httpClient
	}
	client, err := genai.NewClient(context.Background(), cc)
	if err != nil {
		return nil, fmt.Errorf("gemini: init client: %w", err)
	}
	return &GeminiProvider{provider: "gemini", client: client}, nil
}

func (p *GeminiProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if err := req.Validate(); err != nil {
		return ChatResponse{}, err
	}
	contents := mapMessagesToGemini(req.Messages)
	config := p.buildConfig(req)
	resp, err := p.client.Models.GenerateContent(ctx, req.Model, contents, config)
	if err != nil && isGeminiThinkingError(err) && config.ThinkingConfig != nil {
		config.ThinkingConfig = nil
		resp, err = p.client.Models.GenerateContent(ctx, req.Model, contents, config)
	}
	if err != nil {
		return ChatResponse{}, err
	}
	return p.mapResponse(resp, req.Model), nil
}

func (p *GeminiProvider) Stream(ctx context.Context, req ChatRequest) (<-chan StreamChunk, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	contents := mapMessagesToGemini(req.Messages)
	config := p.buildConfig(req)

	ch := make(chan StreamChunk, 128)
	go func() {
		defer close(ch)
		const maxRetries = 3
		thinkingStripped := false
		for attempt := 0; attempt <= maxRetries; attempt++ {
			var retry, stripThinking bool
			// Unlike the anthropic/openai providers — whose first request
			// blocks on response headers BEFORE the channel is returned, so
			// the agent's idle watchdog is not yet armed — the genai iterator
			// hides the header wait inside its first yield. The whole stream,
			// including that wait, must therefore run inside the heartbeat
			// window or a queued request (headers withheld up to
			// http.go's 5-minute ResponseHeaderTimeout) is killed by the
			// agent's 2-minute idle watchdog. Progress chunks carry no payload,
			// so heartbeats that overlap normal streaming are ignored by
			// consumers by design (StreamChunk.Progress).
			var cancelled bool
			heartbeatDuring(ch, req.Model, func() {
				if attempt > 0 {
					select {
					case <-time.After(streamRetryDelay(attempt - 1)):
					case <-ctx.Done():
						cancelled = true
						return
					}
				}
				retry, stripThinking = p.consumeStream(ctx, ch, req.Model, contents, config, attempt < maxRetries)
			})
			if cancelled {
				ch <- StreamChunk{Err: ctx.Err(), Done: true}
				return
			}
			if !retry {
				return
			}
			if stripThinking && !thinkingStripped && config.ThinkingConfig != nil {
				config.ThinkingConfig = nil
				thinkingStripped = true
			}
		}
	}()
	return ch, nil
}

func (p *GeminiProvider) buildConfig(req ChatRequest) *genai.GenerateContentConfig {
	config := &genai.GenerateContentConfig{
		// The SDK auto-resumes truncated streams by default (continuation.go),
		// which would swallow the MAX_TOKENS stop reason the agent relies on
		// for output-truncation handling (pkg/agent react.go's
		// isOutputTruncation) and silently merge what the agent models as
		// separate turns.
		AutomaticContinuation: genai.Ptr(false),
	}
	if req.MaxTokens != nil {
		config.MaxOutputTokens = int32(*req.MaxTokens)
	}
	if req.Temperature != nil {
		config.Temperature = genai.Ptr(float32(*req.Temperature))
	}
	if req.SystemPrompt != "" {
		config.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{{Text: req.SystemPrompt}},
		}
	}
	if level := mapThinkingLevel(req.ReasoningEffort); level != "" {
		config.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: level}
	}
	if len(req.Tools) > 0 {
		config.Tools = mapToolsToGemini(req.Tools)
	}
	return config
}

// consumeStream drains one GenerateContentStream iterator onto ch. Gemini
// emits complete function calls in a single part (no argument fragments), so
// there is no incremental toolCallBuilder here — each FunctionCall part is a
// finished models.ToolCall.
func (p *GeminiProvider) consumeStream(
	ctx context.Context,
	ch chan<- StreamChunk,
	model string,
	contents []*genai.Content,
	config *genai.GenerateContentConfig,
	retryable bool,
) (retry bool, stripThinking bool) {
	var contentBuf strings.Builder
	var toolCalls []models.ToolCall
	var lastUsage *Usage
	var stopReason string
	var emitted bool

	for resp, err := range p.client.Models.GenerateContentStream(ctx, model, contents, config) {
		if err != nil {
			if !emitted && retryable && isGeminiThinkingError(err) && config.ThinkingConfig != nil {
				return true, true
			}
			if !emitted && retryable && isRetryableGeminiStreamErr(err) {
				return true, false
			}
			ch <- StreamChunk{Err: err, Done: true}
			return false, false
		}
		if resp == nil {
			continue
		}
		if u := resp.UsageMetadata; u != nil && (u.PromptTokenCount > 0 || u.CandidatesTokenCount > 0) {
			lastUsage = &Usage{
				InputTokens:  int(u.PromptTokenCount),
				OutputTokens: int(u.CandidatesTokenCount) + int(u.ThoughtsTokenCount),
				TotalTokens:  int(u.TotalTokenCount),
			}
		}
		if len(resp.Candidates) == 0 {
			continue
		}
		cand := resp.Candidates[0]
		if cand == nil {
			continue
		}
		if cand.FinishReason != "" {
			// Lowercased so agent-side consumers matching openai-style stop
			// reasons ("max_tokens") recognize Gemini's "MAX_TOKENS".
			stopReason = strings.ToLower(string(cand.FinishReason))
		}
		if cand.Content == nil {
			continue
		}
		for _, part := range cand.Content.Parts {
			if part == nil {
				continue
			}
			switch {
			case part.Text != "" && part.Thought:
				// Thought parts carry no assistant content but ARE stream
				// activity: without a signal here pkg/agent's idle watchdog
				// sees total silence for the whole reasoning phase (same
				// discipline as anthropic's thinking_delta / openai-compat's
				// reasoning_content handling).
				emitted = true
				ch <- StreamChunk{Model: model, Progress: true}
			case part.Text != "":
				emitted = true
				ch <- StreamChunk{Model: model, Delta: part.Text}
				contentBuf.WriteString(part.Text)
			case part.FunctionCall != nil:
				emitted = true
				tc := models.ToolCall{
					ID:        part.FunctionCall.ID,
					Name:      part.FunctionCall.Name,
					Arguments: part.FunctionCall.Args,
				}
				toolCalls = append(toolCalls, tc)
				// Intermediate emission is gated on a non-empty ID: downstream
				// merge (pkg/agent mergeToolCalls) only dedups by ID, so an
				// empty-ID call emitted here AND in the final Done chunk would
				// execute twice. Gemini's FunctionCall.ID is optional, so the
				// empty case is common — there the liveness-only Progress chunk
				// carries the activity and Done is the call's single carrier.
				if tc.ID != "" {
					ch <- StreamChunk{Model: model, ToolCalls: []models.ToolCall{tc}}
				} else {
					ch <- StreamChunk{Model: model, Progress: true}
				}
			}
		}
	}
	msg := models.Message{Role: models.RoleAI, Content: contentBuf.String(), ToolCalls: toolCalls}
	ch <- StreamChunk{Model: model, Message: &msg, ToolCalls: toolCalls, Usage: lastUsage, Stop: stopReason, Done: true}
	return false, false
}

func (p *GeminiProvider) mapResponse(resp *genai.GenerateContentResponse, model string) ChatResponse {
	if resp == nil || len(resp.Candidates) == 0 {
		return ChatResponse{Model: model}
	}
	cand := resp.Candidates[0]
	if cand == nil {
		return ChatResponse{Model: model}
	}
	var content string
	var toolCalls []models.ToolCall
	if cand.Content != nil {
		for _, part := range cand.Content.Parts {
			if part == nil {
				continue
			}
			switch {
			case part.Text != "" && !part.Thought:
				content += part.Text
			case part.FunctionCall != nil:
				toolCalls = append(toolCalls, models.ToolCall{
					ID:        part.FunctionCall.ID,
					Name:      part.FunctionCall.Name,
					Arguments: part.FunctionCall.Args,
				})
			}
		}
	}
	m := models.Message{Role: models.RoleAI, Content: content, ToolCalls: toolCalls}
	var usage Usage
	if u := resp.UsageMetadata; u != nil && (u.PromptTokenCount > 0 || u.CandidatesTokenCount > 0) {
		usage = Usage{
			InputTokens:  int(u.PromptTokenCount),
			OutputTokens: int(u.CandidatesTokenCount) + int(u.ThoughtsTokenCount),
			TotalTokens:  int(u.TotalTokenCount),
		}
	}
	// 优先使用服务端返回的模型名，如果为空则回退到请求时的模型名
	actualModel := resp.ModelVersion
	if actualModel == "" {
		actualModel = model
	}
	return ChatResponse{Model: actualModel, Message: m, Usage: usage, Stop: strings.ToLower(string(cand.FinishReason))}
}

// --- message mapping ---

func mapMessagesToGemini(msgs []models.Message) []*genai.Content {
	var result []*genai.Content
	for _, m := range msgs {
		switch m.Role {
		case models.RoleHuman:
			if len(m.Images) > 0 {
				parts := make([]*genai.Part, 0, len(m.Images)+1)
				if content := strings.TrimSpace(m.Content); content != "" {
					parts = append(parts, &genai.Part{Text: content})
				}
				for _, img := range m.Images {
					// genai.Blob wants raw bytes; models.MessageImage stores
					// base64. Undecodable data is skipped rather than failing
					// the whole request over one attachment.
					if data, err := base64.StdEncoding.DecodeString(img.Base64); err == nil {
						parts = append(parts, &genai.Part{
							InlineData: &genai.Blob{MIMEType: img.MimeType, Data: data},
						})
					}
				}
				result = appendOrMergeGeminiUser(result, &genai.Content{Role: genai.RoleUser, Parts: parts})
			} else {
				result = appendOrMergeGeminiUser(result, &genai.Content{
					Role:  genai.RoleUser,
					Parts: []*genai.Part{{Text: ensureContent(m.Content, "user")}},
				})
			}
		case models.RoleAI:
			parts := make([]*genai.Part, 0, len(m.ToolCalls)+1)
			if strings.TrimSpace(m.Content) != "" {
				parts = append(parts, &genai.Part{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				args := tc.Arguments
				if args == nil {
					args = map[string]any{}
				}
				parts = append(parts, &genai.Part{
					FunctionCall: &genai.FunctionCall{ID: tc.ID, Name: tc.Name, Args: args},
				})
			}
			if len(parts) == 0 {
				parts = append(parts, &genai.Part{Text: "(no response text)"})
			}
			result = append(result, &genai.Content{Role: genai.RoleModel, Parts: parts})
		case models.RoleTool:
			content := ensureContent(m.Content, "tool")
			if m.ToolResult != nil {
				// Gemini expects function responses under the user role, with
				// the payload keyed "output" (or "error" for failed calls) —
				// the shape the Python SDK and API examples use.
				resp := map[string]any{"output": content}
				if m.ToolResult.Status == models.CallStatusFailed {
					resp = map[string]any{"error": content}
				}
				result = appendOrMergeGeminiUser(result, &genai.Content{
					Role: genai.RoleUser,
					Parts: []*genai.Part{{
						FunctionResponse: &genai.FunctionResponse{
							ID:       m.ToolResult.CallID,
							Name:     m.ToolResult.ToolName,
							Response: resp,
						},
					}},
				})
			} else {
				result = appendOrMergeGeminiUser(result, &genai.Content{
					Role:  genai.RoleUser,
					Parts: []*genai.Part{{Text: content}},
				})
			}
		}
	}
	return result
}

// appendOrMergeGeminiUser merges consecutive user-role contents (RoleTool
// maps to "user" too), mirroring anthropic.go's appendOrMergeUser: tool
// responses followed by a trailing human hint must not produce adjacent
// same-role contents some backends reject.
func appendOrMergeGeminiUser(msgs []*genai.Content, next *genai.Content) []*genai.Content {
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == genai.RoleUser {
		msgs[len(msgs)-1].Parts = append(msgs[len(msgs)-1].Parts, next.Parts...)
		return msgs
	}
	return append(msgs, next)
}

// --- tool mapping ---

func mapToolsToGemini(tools []models.Tool) []*genai.Tool {
	decls := make([]*genai.FunctionDeclaration, 0, len(tools))
	for _, t := range tools {
		d := &genai.FunctionDeclaration{
			Name:        t.Name,
			Description: t.Description,
		}
		if t.InputSchema != nil {
			d.Parameters = convertSchemaMap(t.InputSchema)
		}
		decls = append(decls, d)
	}
	return []*genai.Tool{{FunctionDeclarations: decls}}
}

// convertSchemaMap converts a JSON-Schema-shaped map (what tools declare in
// models.Tool.InputSchema) into genai's typed Schema. Only the subset the
// API documents (type/properties/items/required/description/enum/format) is
// carried over; unknown keys are dropped rather than rejected.
func convertSchemaMap(m map[string]any) *genai.Schema {
	s := &genai.Schema{}
	if t, ok := m["type"].(string); ok {
		switch strings.ToLower(t) {
		case "object":
			s.Type = genai.TypeObject
		case "array":
			s.Type = genai.TypeArray
		case "string":
			s.Type = genai.TypeString
		case "number":
			s.Type = genai.TypeNumber
		case "integer":
			s.Type = genai.TypeInteger
		case "boolean", "bool":
			s.Type = genai.TypeBoolean
		}
	}
	if s.Type == "" {
		if _, ok := m["properties"]; ok {
			s.Type = genai.TypeObject
		} else if _, ok := m["items"]; ok {
			s.Type = genai.TypeArray
		}
	}
	if d, ok := m["description"].(string); ok {
		s.Description = d
	}
	if e, ok := toStrSlice(m["enum"]); ok {
		s.Enum = e
	}
	if f, ok := m["format"].(string); ok {
		s.Format = f
	}
	if props, ok := m["properties"].(map[string]any); ok && len(props) > 0 {
		s.Properties = make(map[string]*genai.Schema, len(props))
		for name, sub := range props {
			if subMap, ok := sub.(map[string]any); ok {
				s.Properties[name] = convertSchemaMap(subMap)
			}
		}
	}
	if items, ok := m["items"].(map[string]any); ok {
		s.Items = convertSchemaMap(items)
	}
	if req, ok := toStrSlice(m["required"]); ok {
		s.Required = req
	}
	return s
}

// mapThinkingLevel maps the provider-agnostic ReasoningEffort onto Gemini's
// ThinkingLevel. Anything meaning "off" (or unrecognized) returns "" — no
// ThinkingConfig is sent and the model's default dynamic thinking applies,
// mirroring how openai_compat treats non low/medium/high values.
func mapThinkingLevel(effort string) genai.ThinkingLevel {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "minimal":
		return genai.ThinkingLevelMinimal
	case "low":
		return genai.ThinkingLevelLow
	case "medium":
		return genai.ThinkingLevelMedium
	case "high":
		return genai.ThinkingLevelHigh
	default:
		return ""
	}
}

// --- error classification ---

func isRetryableGeminiStreamErr(err error) bool {
	var apierr genai.APIError
	if errors.As(err, &apierr) {
		if apierr.Code == 429 || apierr.Code >= 500 {
			return true
		}
		if apierr.Code != 0 {
			return false
		}
	}
	return isTransientStreamError(err)
}

// isGeminiThinkingError reports whether a 400 was caused by the
// ThinkingConfig being rejected by the model (e.g. non-thinking models such
// as gemini-2.0-flash), so the caller can strip it and retry. Google spells
// the field camelCase ("thinkingConfig"), snake_case ("thinking_level") and
// prose ("thinking budget") across error shapes, so matching runs on a
// separator-stripped lowercased string.
func isGeminiThinkingError(err error) bool {
	if err == nil {
		return false
	}
	compact := strings.NewReplacer("_", "", " ", "").Replace(strings.ToLower(err.Error()))
	return strings.Contains(compact, "thinkingconfig") ||
		strings.Contains(compact, "thinkinglevel") ||
		strings.Contains(compact, "thinkingbudget")
}
