// Copyright 2026 Simone Vellei
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package anthropic

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"strings"

	anthropicapi "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/google/uuid"

	"github.com/henomis/phero/v2/llm"
)

// Client implements llm.LLM using Anthropic's Messages API.
var _ llm.LLM = (*Client)(nil)

const (
	// DefaultModel is the Anthropic model used when no explicit model option is provided.
	//
	// We keep it as an Anthropic-native name; OpenAI-style model names are accepted
	// too and will be mapped via OpenAIModelToAnthropic.
	DefaultModel = "claude-sonnet-4-6"

	// DefaultMaxTokens is the default max_tokens value used for requests. It
	// leaves room for long answers, such as a file written by a coding agent's
	// tool call, while staying low enough for a buffered (non-streaming)
	// request.
	DefaultMaxTokens int64 = 16384

	// DefaultTemperature is the default sampling temperature used for requests.
	//
	// It matches the Anthropic Messages API default so that an unconfigured client
	// behaves identically to omitting the parameter.
	DefaultTemperature float32 = 1.0
)

// Effort is the value of the Anthropic output_config.effort request field, which
// controls how much reasoning and output effort the model spends on a request.
//
// Higher effort trades token spend for thoroughness. The API default is
// EffortHigh; leaving the option unset omits the field entirely.
type Effort string

const (
	// EffortLow is the cheapest setting, suited to simple tasks and sub-agents.
	EffortLow Effort = "low"
	// EffortMedium trades some thoroughness for a lower token spend.
	EffortMedium Effort = "medium"
	// EffortHigh is the API default.
	EffortHigh Effort = "high"
	// EffortXHigh sits between EffortHigh and EffortMax and is a good default for
	// coding and agentic work on recent models.
	EffortXHigh Effort = "xhigh"
	// EffortMax is the most thorough and most expensive setting.
	EffortMax Effort = "max"
)

// Client is an llm.LLM implementation that uses github.com/anthropics/anthropic-sdk-go.
type Client struct {
	client anthropicapi.Client

	apiKey           string
	baseURL          string
	model            string
	temperature      float32
	temperatureSet   bool
	maxTokens        int64
	promptCaching    bool
	cacheTTL         CacheTTL
	noStrictTools    bool
	thinkingbudget   int64
	thinkingAdaptive bool
	effort           Effort
}

// Option configures a Client created by New.
type Option func(*Client)

// New constructs a new Client with the given API key and applies any options.
//
// If apiKey is empty, the underlying SDK will fall back to environment variables
// (ANTHROPIC_API_KEY / ANTHROPIC_AUTH_TOKEN) as per anthropic-sdk-go behavior.
func New(apiKey string, opts ...Option) *Client {
	c := &Client{
		apiKey:      strings.TrimSpace(apiKey),
		model:       DefaultModel,
		maxTokens:   DefaultMaxTokens,
		temperature: DefaultTemperature,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	clientOpts := []option.RequestOption{}
	if c.apiKey != "" {
		clientOpts = append(clientOpts, option.WithAPIKey(c.apiKey))
	}

	if c.baseURL != "" {
		clientOpts = append(clientOpts, option.WithBaseURL(c.baseURL))
	}

	c.client = anthropicapi.NewClient(clientOpts...)

	return c
}

// Execute calls the Anthropic Messages API with the given messages and tools.
//
// It converts the response to a Phero assistant message, including any tool calls.
//
// A request whose max_tokens implies more than ten minutes of generation cannot
// be made as a single buffered call — the SDK refuses it outright ("streaming is
// required for operations that may take longer than 10 minutes"). Rather than
// hand that constraint to every caller, Execute then streams the same request
// and assembles the reply, so a large max_tokens (which agentic and coding work
// wants) behaves like any other call. See executeStreaming.
func (c *Client) Execute(ctx context.Context, messages []llm.Message, opts ...llm.CallOption) (*llm.Result, error) {
	params, err := c.buildParams(messages, opts)
	if err != nil {
		return nil, err
	}

	if requiresStreaming(params) {
		return c.executeStreaming(ctx, messages, opts)
	}

	res, err := c.client.Messages.New(ctx, params)
	if err != nil {
		return nil, wrapAPIError(err)
	}

	msg, err := messageFromAnthropic(res)
	if err != nil {
		return nil, err
	}

	model := string(res.Model)
	if model == "" {
		model = strings.TrimSpace(c.model)
	}

	return &llm.Result{
		Message:         msg,
		Model:           model,
		Usage:           usageFromAnthropic(res.Usage),
		FinishReason:    finishReasonFromAnthropic(res.StopReason),
		RawFinishReason: string(res.StopReason),
	}, nil
}

// Provider returns "anthropic".
func (c *Client) Provider() string { return providerName }

// Model returns the configured model.
func (c *Client) Model() string { return strings.TrimSpace(c.model) }

// usageFromAnthropic converts Anthropic usage. Anthropic counts thinking in
// output_tokens without a separate figure, so ReasoningTokens stays zero.
func usageFromAnthropic(u anthropicapi.Usage) *llm.Usage {
	return &llm.Usage{
		InputTokens:      int(u.InputTokens),
		OutputTokens:     int(u.OutputTokens),
		CacheReadTokens:  int(u.CacheReadInputTokens),
		CacheWriteTokens: int(u.CacheCreationInputTokens),
	}
}

// finishReasonFromAnthropic maps an Anthropic stop reason to the common set.
func finishReasonFromAnthropic(r anthropicapi.StopReason) llm.FinishReason {
	switch r {
	case "":
		return ""
	case anthropicapi.StopReasonEndTurn, anthropicapi.StopReasonStopSequence, anthropicapi.StopReasonPauseTurn:
		return llm.FinishStop
	case anthropicapi.StopReasonMaxTokens:
		return llm.FinishLength
	case anthropicapi.StopReasonToolUse:
		return llm.FinishToolCalls
	case anthropicapi.StopReasonRefusal:
		return llm.FinishContentFilter
	default:
		return llm.FinishError
	}
}

// buildParams converts Phero messages and call options into Anthropic request
// params, applying the thinking, temperature, max-tokens, and prompt-caching
// options. It is shared by the buffered Execute and the streaming ExecuteStream.
//
//nolint:cyclop
func (c *Client) buildParams(messages []llm.Message, opts []llm.CallOption) (anthropicapi.MessageNewParams, error) {
	cfg := llm.NewCallConfig(opts...)
	if err := cfg.Validate(); err != nil {
		return anthropicapi.MessageNewParams{}, err
	}

	system, anthropicMessages, err := messagesToAnthropic(messages)
	if err != nil {
		return anthropicapi.MessageNewParams{}, err
	}

	maxTokens := c.maxTokens
	if cfg.MaxOutputTokens > 0 {
		maxTokens = int64(cfg.MaxOutputTokens)
	}

	answerTokens := maxTokens
	params := anthropicapi.MessageNewParams{
		Model:    anthropicapi.Model(strings.TrimSpace(c.model)),
		Messages: anthropicMessages,
		System:   system,
	}

	if c.effort != "" {
		params.OutputConfig.Effort = anthropicapi.OutputConfigEffort(c.effort)
	}

	if f := cfg.ResponseFormat; f != nil {
		params.OutputConfig.Format = anthropicapi.JSONOutputFormatParam{Schema: anthropicOutputSchema(f)}
	}

	switch {
	case c.thinkingAdaptive:
		// Adaptive thinking lets the model decide when and how much to reason; its
		// depth is steered by WithEffort. Temperature is omitted, as the models
		// that support adaptive thinking reject it.
		adaptive := anthropicapi.NewThinkingConfigAdaptiveParam()
		params.Thinking = anthropicapi.ThinkingConfigParamUnion{OfAdaptive: &adaptive}
	case c.thinkingbudget > 0:
		// Extended thinking requires max_tokens > budget and disallows a custom
		// temperature, so we omit temperature and ensure headroom above the budget.
		if maxTokens <= c.thinkingbudget {
			maxTokens = c.thinkingbudget + answerTokens
		}

		params.Thinking = anthropicapi.ThinkingConfigParamOfEnabled(c.thinkingbudget)
	case c.effort != "" && !c.temperatureSet:
		// Models that accept output_config.effort generally reject temperature, so
		// the default is not sent unless the caller asked for it explicitly.
	default:
		params.Temperature = param.NewOpt(float64(c.temperature))
	}

	params.MaxTokens = maxTokens

	// tool_choice goes only with tools: Validate already rejects required and
	// forced choices without them, and with no tools auto and none hold anyway.
	if len(cfg.Tools) > 0 {
		params.Tools = anthropicTools(cfg.Tools, c.noStrictTools)

		if cfg.ToolChoice != nil {
			params.ToolChoice = toolChoiceToAnthropic(cfg.ToolChoice)
		}
	}

	if c.promptCaching {
		applyPromptCaching(&params, c.cacheTTL)
	}

	return params, nil
}

// toolChoiceToAnthropic maps a tool choice to the tool_choice union. Anthropic
// names "required" as "any".
func toolChoiceToAnthropic(tc *llm.ToolChoice) anthropicapi.ToolChoiceUnionParam {
	switch tc.Mode {
	case llm.ToolChoiceNone:
		none := anthropicapi.NewToolChoiceNoneParam()
		return anthropicapi.ToolChoiceUnionParam{OfNone: &none}
	case llm.ToolChoiceRequired:
		return anthropicapi.ToolChoiceUnionParam{OfAny: &anthropicapi.ToolChoiceAnyParam{}}
	case llm.ToolChoiceTool:
		return anthropicapi.ToolChoiceParamOfTool(tc.Name)
	case llm.ToolChoiceAuto:
	}

	return anthropicapi.ToolChoiceUnionParam{OfAuto: &anthropicapi.ToolChoiceAutoParam{}}
}

// anthropicOutputSchema returns the schema sent as output_config.format.
// Anthropic has no separate description field, so a format's description is
// carried as the schema's own top-level description, on a copy.
func anthropicOutputSchema(f *llm.ResponseFormat) map[string]any {
	schema := f.Schema()
	if f.Description() == "" {
		return schema
	}

	if _, ok := schema["description"]; ok {
		return schema
	}

	out := make(map[string]any, len(schema)+1)
	maps.Copy(out, schema)
	out["description"] = f.Description()

	return out
}

// applyPromptCaching places cache_control breakpoints, at most four as the
// API allows. Anthropic caches the request prefix (tools, then system, then
// messages) up to and including a breakpoint:
//   - the last tool definition, which caches the tool list;
//   - the first system block (the agent's stable system prompt);
//   - the end of the first message, when there are several: after a
//     compaction, the summary and the pinned task, which change only at the
//     next compaction (otherwise the task the conversation started with);
//   - the last content block of the last message. This one moves forward with
//     every request, so each call of a long tool-using conversation reads the
//     previous call's whole prompt from the cache and pays full price only for
//     the new turn.
func applyPromptCaching(params *anthropicapi.MessageNewParams, ttl CacheTTL) {
	cc := anthropicapi.NewCacheControlEphemeralParam()
	if ttl != "" {
		cc.TTL = anthropicapi.CacheControlEphemeralTTL(ttl)
	}

	if n := len(params.Tools); n > 0 {
		if tool := params.Tools[n-1].OfTool; tool != nil {
			tool.CacheControl = cc
		}
	}

	if len(params.System) > 0 {
		params.System[0].CacheControl = cc
	}

	if n := len(params.Messages); n > 1 {
		markLastBlock(params.Messages[0].Content, cc)
	}

	if n := len(params.Messages); n > 0 {
		markLastBlock(params.Messages[n-1].Content, cc)
	}
}

// markLastBlock puts cc on the last block of blocks that can carry one.
func markLastBlock(blocks []anthropicapi.ContentBlockParamUnion, cc anthropicapi.CacheControlEphemeralParam) {
	for i := len(blocks) - 1; i >= 0; i-- {
		// Thinking blocks cannot carry a breakpoint; the block before can.
		if c := blocks[i].GetCacheControl(); c != nil {
			*c = cc

			return
		}
	}
}

// toolCallInput decodes a stored tool call's arguments into the JSON object a
// tool_use block needs. Arguments that are empty, not valid JSON or not an
// object (a model's output cut off at the token limit, or a call made by
// another provider) become an empty object: the tool call already got an
// error result, and failing the whole request would make the conversation
// unusable.
func toolCallInput(arguments string) map[string]any {
	input := map[string]any{}
	if args := strings.TrimSpace(arguments); args != "" {
		if err := json.Unmarshal([]byte(args), &input); err != nil || input == nil {
			return map[string]any{}
		}
	}

	return input
}

// messagesToAnthropic converts Phero messages to Anthropic wire types.
//
// System messages are collected and returned separately as required by the Anthropic API.
//
// Consecutive messages that map to the same Anthropic role are merged into a
// single turn. This is required for correctness: Phero (like OpenAI) models each
// tool result as its own RoleTool message, but Anthropic requires that all
// tool_result blocks answering a parallel-tool-call turn be delivered together in
// a single user message — and that no other message sit between the assistant's
// tool_use turn and that user turn. Without merging, parallel tool calls produce
// separate consecutive user messages, which Anthropic rejects (or which silently
// degrades future parallel tool use).
//
//nolint:gocognit,funlen
func messagesToAnthropic(messages []llm.Message) ([]anthropicapi.TextBlockParam, []anthropicapi.MessageParam, error) {
	var systemParts []string

	out := make([]anthropicapi.MessageParam, 0, len(messages))

	// pending accumulates content blocks for consecutive messages that share the
	// same Anthropic role (user or assistant); flush emits the merged turn.
	var (
		pendingRole string
		pending     []anthropicapi.ContentBlockParamUnion
	)

	flush := func() {
		if len(pending) == 0 {
			return
		}

		switch pendingRole {
		case llm.RoleAssistant:
			out = append(out, anthropicapi.NewAssistantMessage(pending...))
		default:
			out = append(out, anthropicapi.NewUserMessage(pending...))
		}

		pending = nil
		pendingRole = ""
	}

	// add appends blocks under the given Anthropic role, flushing first if the
	// role changes so each emitted turn holds a single role's blocks.
	add := func(role string, blocks ...anthropicapi.ContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}

		if pendingRole != "" && pendingRole != role {
			flush()
		}

		pendingRole = role

		pending = append(pending, blocks...)
	}

	for _, m := range messages {
		switch m.Role {
		case llm.RoleSystem:
			text := m.TextContent()
			if strings.TrimSpace(text) != "" {
				systemParts = append(systemParts, text)
			}

		case llm.RoleUser:
			blocks := contentBlocksToAnthropic(m.Parts)

			add(llm.RoleUser, blocks...)

		case llm.RoleAssistant:
			blocks := make([]anthropicapi.ContentBlockParamUnion, 0, len(m.Parts)+len(m.ToolCalls))
			// Thinking blocks must precede other content. Anthropic also requires
			// them (with their signature) to be replayed when the turn is followed
			// by tool results under extended thinking.
			for _, p := range m.Parts {
				switch p.Type {
				case llm.ContentTypeReasoning:
					if strings.TrimSpace(p.Text) != "" {
						blocks = append(blocks, anthropicapi.NewThinkingBlock(p.Signature, p.Text))
					}
				case llm.ContentTypeRedactedReasoning:
					if p.Text != "" {
						blocks = append(blocks, anthropicapi.NewRedactedThinkingBlock(p.Text))
					}
				case llm.ContentTypeText, llm.ContentTypeImageURL, llm.ContentTypeImageBase64:
					// handled in the separate loop below
				}
			}

			thinking := len(blocks)

			for _, p := range m.Parts {
				if p.Type == llm.ContentTypeText && strings.TrimSpace(p.Text) != "" {
					blocks = append(blocks, anthropicapi.NewTextBlock(p.Text))
				}
			}

			for _, tc := range m.ToolCalls {
				id := strings.TrimSpace(tc.ID)
				if id == "" {
					id = uuid.NewString()
				}

				blocks = append(blocks, anthropicapi.NewToolUseBlock(id, toolCallInput(tc.Function.Arguments), tc.Function.Name))
			}

			// A turn cut or refused while thinking: Anthropic rejects an assistant
			// message that ends in a thinking block.
			if len(blocks) == thinking {
				continue
			}

			add(llm.RoleAssistant, blocks...)

		case llm.RoleTool:
			toolUseID := strings.TrimSpace(m.ToolCallID)
			if toolUseID == "" {
				return nil, nil, ErrToolMessageMissingToolCallID
			}
			// Build tool result content blocks from parts. Tool results map to the
			// user role and are merged with adjacent tool results into one turn.
			content := toolResultContentToAnthropic(m.Parts)

			toolBlock := anthropicapi.ToolResultBlockParam{
				ToolUseID: toolUseID,
				Content:   content,
			}
			if m.ToolError {
				toolBlock.IsError = param.NewOpt(true)
			}

			add(llm.RoleUser, anthropicapi.ContentBlockParamUnion{OfToolResult: &toolBlock})

		default:
			return nil, nil, &UnsupportedRoleError{Role: m.Role}
		}
	}

	flush()

	// One block per system message, so a cache breakpoint can sit after the
	// stable system prompt, before a summary that changes more often.
	system := make([]anthropicapi.TextBlockParam, 0, len(systemParts))
	for _, text := range systemParts {
		system = append(system, anthropicapi.TextBlockParam{Text: strings.TrimSpace(text)})
	}

	if len(system) == 0 {
		system = nil
	}

	return system, out, nil
}

// contentBlocksToAnthropic converts Phero ContentParts to Anthropic content block params.
func contentBlocksToAnthropic(parts []llm.ContentPart) []anthropicapi.ContentBlockParamUnion {
	blocks := make([]anthropicapi.ContentBlockParamUnion, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case llm.ContentTypeText:
			if strings.TrimSpace(p.Text) != "" {
				blocks = append(blocks, anthropicapi.NewTextBlock(p.Text))
			}
		case llm.ContentTypeImageURL:
			blocks = append(blocks, anthropicapi.NewImageBlock(
				anthropicapi.URLImageSourceParam{URL: p.ImageURL},
			))
		case llm.ContentTypeImageBase64:
			blocks = append(blocks, anthropicapi.NewImageBlock(
				anthropicapi.Base64ImageSourceParam{
					Data:      p.ImageBase64,
					MediaType: anthropicapi.Base64ImageSourceMediaType(p.MIMEType),
				},
			))
		case llm.ContentTypeReasoning, llm.ContentTypeRedactedReasoning:
			// not valid in tool content blocks; skip
		}
	}

	return blocks
}

// toolResultContentToAnthropic converts Phero ContentParts to Anthropic ToolResultBlockParamContentUnion entries.
//
// Text parts become text blocks; image-URL parts become image blocks.
// This allows tools to return images as part of their result.
func toolResultContentToAnthropic(parts []llm.ContentPart) []anthropicapi.ToolResultBlockParamContentUnion {
	content := make([]anthropicapi.ToolResultBlockParamContentUnion, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case llm.ContentTypeText:
			text := p.Text
			content = append(content, anthropicapi.ToolResultBlockParamContentUnion{
				OfText: &anthropicapi.TextBlockParam{Text: text},
			})
		case llm.ContentTypeImageURL:
			imgBlock := anthropicapi.ImageBlockParam{
				Source: anthropicapi.ImageBlockParamSourceUnion{
					OfURL: &anthropicapi.URLImageSourceParam{URL: p.ImageURL},
				},
			}
			content = append(content, anthropicapi.ToolResultBlockParamContentUnion{
				OfImage: &imgBlock,
			})
		case llm.ContentTypeImageBase64:
			imgBlock := anthropicapi.ImageBlockParam{
				Source: anthropicapi.ImageBlockParamSourceUnion{
					OfBase64: &anthropicapi.Base64ImageSourceParam{
						Data:      p.ImageBase64,
						MediaType: anthropicapi.Base64ImageSourceMediaType(p.MIMEType),
					},
				},
			}
			content = append(content, anthropicapi.ToolResultBlockParamContentUnion{
				OfImage: &imgBlock,
			})
		case llm.ContentTypeReasoning, llm.ContentTypeRedactedReasoning:
			// not valid in tool result content; skip
		}
	}

	return content
}

// messageFromAnthropic converts an Anthropic API response to a Phero Message.
func messageFromAnthropic(m *anthropicapi.Message) (*llm.Message, error) {
	if m == nil {
		return nil, &NilResponseError{}
	}

	parts := make([]llm.ContentPart, 0)
	toolCalls := make([]llm.ToolCall, 0)

	for _, b := range m.Content {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, llm.Text(b.Text))
			}
		case "thinking":
			if strings.TrimSpace(b.Thinking) != "" {
				parts = append(parts, llm.Reasoning(b.Thinking, b.Signature))
			}
		case "redacted_thinking":
			if b.Data != "" {
				parts = append(parts, llm.RedactedReasoning(b.Data))
			}
		case "tool_use":
			args := normalizeToolArguments(b.Input)

			toolCalls = append(toolCalls, llm.ToolCall{
				ID:   b.ID,
				Type: llm.ToolTypeFunction,
				Function: llm.FunctionCall{
					Name:      b.Name,
					Arguments: args,
				},
			})
		default:
			// Ignore other block kinds (server tool results, etc.).
		}
	}

	msg := &llm.Message{
		Role:      llm.RoleAssistant,
		Parts:     parts,
		ToolCalls: toolCalls,
	}

	return msg, nil
}

var legacyAntmlParameterEnd = regexp.MustCompile(`(?i)(?:</antml[-:]parameter>|\\u003c/antml[-:]parameter\\u003e)`)

// normalizeToolArguments removes a legacy AntML parameter delimiter that can
// leak into structured tool input when an Anthropic-compatible endpoint parses
// a literal `>` at the end of an XML-style parameter. Only the exact closing
// marker is changed, and malformed JSON is returned untouched.
func normalizeToolArguments(input json.RawMessage) string {
	args := strings.TrimSpace(string(input))
	if args == "" {
		return "{}"
	}

	normalized := legacyAntmlParameterEnd.ReplaceAllString(args, ">")
	if normalized == args || !json.Valid([]byte(normalized)) {
		return args
	}

	return normalized
}

func anthropicTools(tools []*llm.Tool, noStrict bool) []anthropicapi.ToolUnionParam {
	out := make([]anthropicapi.ToolUnionParam, 0, len(tools))
	for _, t := range tools {
		if t == nil {
			continue
		}

		strict := t.Strict() && !noStrict
		inputSchema := anthropicToolInputSchema(t.Schema(strict))

		tool := anthropicapi.ToolParam{
			Name:        t.Name(),
			Description: anthropicapi.String(t.Description()),
			InputSchema: inputSchema,
		}
		if strict {
			tool.Strict = anthropicapi.Bool(true)
		}

		out = append(out, anthropicapi.ToolUnionParam{OfTool: &tool})
	}

	return out
}

func anthropicToolInputSchema(schema map[string]any) anthropicapi.ToolInputSchemaParam {
	if schema == nil {
		return anthropicapi.ToolInputSchemaParam{Properties: map[string]any{}}
	}

	properties := schema["properties"]

	required := make([]string, 0)

	if raw, ok := schema["required"]; ok {
		switch v := raw.(type) {
		case []string:
			required = append(required, v...)
		case []any:
			for _, it := range v {
				s, isStr := it.(string)
				if isStr {
					required = append(required, s)
				}
			}
		}
	}

	extra := make(map[string]any)

	for k, v := range schema {
		if k == "type" || k == "properties" || k == "required" {
			continue
		}

		extra[k] = v
	}

	return anthropicapi.ToolInputSchemaParam{
		Properties:  properties,
		Required:    required,
		ExtraFields: extra,
	}
}

// WithBaseURL overrides the Anthropic API base URL.
//
// This is useful for routing requests through a proxy or using a compatible
// endpoint. In tests it can point to an httptest.Server.
func WithBaseURL(baseURL string) Option {
	return func(c *Client) {
		c.baseURL = strings.TrimSpace(baseURL)
	}
}

// WithModel sets the Anthropic model name used for requests (e.g. "claude-...").
func WithModel(model string) Option {
	return func(c *Client) {
		c.model = strings.TrimSpace(model)
	}
}

// WithMaxTokens sets the max_tokens parameter used for Anthropic requests.
func WithMaxTokens(maxTokens int64) Option {
	return func(c *Client) {
		if maxTokens > 0 {
			c.maxTokens = maxTokens
		}
	}
}

// WithTemperature sets the sampling temperature used for Anthropic requests.
//
// When unset, the client uses DefaultTemperature, which matches the Anthropic
// Messages API default. Temperature is ignored when extended thinking is enabled
// via WithThinking (Anthropic requires the default temperature in that mode).
func WithTemperature(temp float32) Option {
	return func(c *Client) {
		c.temperature = temp
		c.temperatureSet = true
	}
}

// WithPromptCaching enables Anthropic prompt caching.
//
// When enabled, the client marks the tool list, the system prompt and the end
// of the conversation as cacheable (ephemeral cache_control breakpoints), so
// repeated requests that share a prefix are billed at the much cheaper
// cache-read rate. The conversation breakpoint moves forward with every
// request: each call of a long agent run reads the previous call's prompt from
// the cache. Cache read/write token counts are reported on Result.Usage
// (CacheReadTokens / CacheWriteTokens).
func WithPromptCaching() Option {
	return func(c *Client) {
		c.promptCaching = true
	}
}

// WithStrictTools chooses whether tools are sent in strict mode; they are by
// default. With false, every tool goes without strict mode and with its schema
// as reflected, where omitempty fields are optional (see llm.Tool.SetStrict),
// for Anthropic-compatible servers that mishandle strict schemas.
func WithStrictTools(strict bool) Option {
	return func(c *Client) {
		c.noStrictTools = !strict
	}
}

// CacheTTL is how long Anthropic keeps a prompt cache entry.
type CacheTTL string

const (
	// CacheTTL5m keeps cache entries for 5 minutes, refreshed on every hit.
	// It is the API default.
	CacheTTL5m CacheTTL = "5m"
	// CacheTTL1h keeps cache entries for an hour. Writing one costs more than
	// a 5-minute entry; it pays off when calls are minutes apart, for example
	// an agent waiting on a human or a slow tool.
	CacheTTL1h CacheTTL = "1h"
)

// WithPromptCacheTTL enables prompt caching, as WithPromptCaching does, with
// cache entries kept for ttl.
func WithPromptCacheTTL(ttl CacheTTL) Option {
	return func(c *Client) {
		c.promptCaching = true
		c.cacheTTL = ttl
	}
}

// WithEffort sets the Anthropic output_config.effort request field.
//
// Effort controls how much reasoning and output effort the model spends: lower
// effort means fewer thinking tokens, less preamble and more consolidated tool
// calls, higher effort means more thorough answers at a higher token spend. When
// unset, the field is omitted and the API default (EffortHigh) applies.
//
// Effort pairs with WithAdaptiveThinking: adaptive thinking decides when to
// reason, effort decides how deeply. It replaces the fixed token budget of
// WithThinking on models where budget_tokens has been removed. Because those
// models also reject the temperature parameter, setting an effort suppresses the
// default temperature; an explicit WithTemperature is still honoured.
func WithEffort(effort Effort) Option {
	return func(c *Client) {
		c.effort = effort
	}
}

// WithAdaptiveThinking enables adaptive extended thinking.
//
// The model decides on its own when and how much to reason; use WithEffort to
// steer the depth. This is the current form of extended thinking: recent models
// (Opus 4.7 and later, Sonnet 5 and the Fable family) reject the fixed
// budget_tokens configuration that WithThinking sends. Reasoning is returned as
// ContentTypeReasoning parts, exactly as with WithThinking.
//
// When both are set, adaptive thinking wins. As with WithThinking, the
// temperature option is not sent.
func WithAdaptiveThinking() Option {
	return func(c *Client) {
		c.thinkingAdaptive = true
	}
}

// WithThinking enables extended thinking with the given token budget.
//
// budgetTokens is the maximum number of tokens the model may spend reasoning; it
// must be positive to take effect. Reasoning is returned as ContentTypeReasoning
// parts on the assistant message (use Message.ReasoningContent to read it) and is
// replayed on later turns so tool use works under extended thinking. When enabled,
// max_tokens is raised above the budget if needed and the temperature option is
// not sent, as required by the Anthropic API.
//
// budget_tokens has been removed from recent Anthropic models, which reject this
// configuration; use WithAdaptiveThinking together with WithEffort there and keep
// WithThinking for Haiku 4.5 and older models.
func WithThinking(budgetTokens int64) Option {
	return func(c *Client) {
		if budgetTokens > 0 {
			c.thinkingbudget = budgetTokens
		}
	}
}
