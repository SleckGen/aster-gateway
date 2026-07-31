package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"aster-gateway/internal/provider"
)

// Chat Completions 正文边界限制单次请求和成功响应的内存占用。
const (
	// MaxChatCompletionRequestBytes 是下游聊天请求允许的最大字节数。
	MaxChatCompletionRequestBytes int64 = 16 << 20
	// maxChatCompletionResponseBytes 是上游非流式聊天成功响应允许的最大字节数。
	maxChatCompletionResponseBytes int64 = 16 << 20
)

// ChatCompletionRequest 保存已经完成最低协议校验的原始 JSON 请求。
type ChatCompletionRequest struct {
	// body 保留所有官方和未来扩展字段，且只能由解析函数构造。
	body json.RawMessage
	// stream 表示上游应返回 Server-Sent Events。
	stream bool
}

// ChatCompletionValidationError 描述可以安全公开的请求字段错误。
type ChatCompletionValidationError struct {
	// Message 是不包含请求正文的固定错误说明。
	Message string
	// Param 是错误关联的顶层字段；空值表示整个正文。
	Param string
	// Code 是供兼容客户端分支判断的稳定错误码。
	Code string
}

// Error 实现 error 接口并只返回安全的固定说明。
func (e *ChatCompletionValidationError) Error() string {
	// Message 由协议解析器内部生成，不拼接原始字段值。
	return e.Message
}

// duplicateJSONFieldError 表示顶层 JSON object 出现重复字段。
type duplicateJSONFieldError struct {
	// Field 是重复字段名称，仅用于本地构造字段级校验错误。
	Field string
}

// Error 实现 error 接口且不包含字段值。
func (e *duplicateJSONFieldError) Error() string {
	// 固定文案避免把完整请求片段带入日志。
	return "duplicate JSON field"
}

// Streaming 返回请求是否明确要求 SSE 流式响应。
func (r ChatCompletionRequest) Streaming() bool {
	// stream 只能由完成类型校验的解析函数设置。
	return r.stream
}

// WithStreamUsage 返回强制上游在流结束前附带累计用量的请求副本。
func (r ChatCompletionRequest) WithStreamUsage() (ChatCompletionRequest, error) {
	// 1. 仅流式且已经完成解析的请求可以追加内部计量选项。
	if !r.stream || len(r.body) == 0 {
		return ChatCompletionRequest{}, newChatValidationError(
			"stream usage requires a streaming request",
			"stream_options",
			"unsupported_value",
		)
	}
	fields, err := decodeJSONObjectFields(r.body)
	if err != nil {
		return ChatCompletionRequest{}, err
	}
	// 2. 保留调用方其他流选项，并只覆盖网关结算必须启用的 include_usage。
	options := make(map[string]json.RawMessage)
	if rawOptions, exists := fields["stream_options"]; exists {
		options, err = decodeJSONObjectFields(rawOptions)
		if err != nil {
			return ChatCompletionRequest{}, err
		}
	}
	options["include_usage"] = json.RawMessage("true")
	rawOptions, err := json.Marshal(options)
	if err != nil {
		return ChatCompletionRequest{}, err
	}
	fields["stream_options"] = rawOptions
	body, err := json.Marshal(fields)
	if err != nil {
		return ChatCompletionRequest{}, err
	}
	// 3. 原字段值继续以 RawMessage 编码，不改变数字精度或未知扩展内容。
	r.body = body
	return r, nil
}

// ParseChatCompletionRequest 校验 Chat Completions 的最低请求契约。
func ParseChatCompletionRequest(body []byte) (ChatCompletionRequest, error) {
	// 1. 解析单个顶层对象并拒绝重复字段和尾随 JSON。
	fields, err := decodeJSONObjectFields(body)
	if err != nil {
		var duplicateErr *duplicateJSONFieldError
		if errors.As(err, &duplicateErr) {
			// duplicateParam 只允许固定协议字段进入公开错误，未知键不会被反射。
			duplicateParam := ""
			if knownChatCompletionParam(duplicateErr.Field) {
				duplicateParam = duplicateErr.Field
			}
			return ChatCompletionRequest{}, newChatValidationError(
				"request body contains a duplicate field",
				duplicateParam,
				"invalid_request",
			)
		}
		return ChatCompletionRequest{}, newChatValidationError(
			"request body must be a single JSON object",
			"",
			"invalid_request",
		)
	}

	// 2. model 必须存在且是非空字符串，但不会被网关改写。
	model, ok := requiredJSONString(fields, "model")
	if !ok || strings.TrimSpace(model) == "" {
		return ChatCompletionRequest{}, newChatValidationError(
			"model must be a non-empty string",
			"model",
			"invalid_request",
		)
	}

	// 3. messages 必须是非空数组；具体消息字段由上游协议实现校验。
	rawMessages, ok := fields["messages"]
	if !ok {
		return ChatCompletionRequest{}, newChatValidationError(
			"messages is required",
			"messages",
			"invalid_request",
		)
	}
	if !nonEmptyJSONArray(rawMessages) {
		return ChatCompletionRequest{}, newChatValidationError(
			"messages must be a non-empty array",
			"messages",
			"invalid_request",
		)
	}

	// 4. stream 可以省略或使用严格布尔值，并决定后续响应模式。
	streaming := false
	if rawStream, exists := fields["stream"]; exists {
		var stream *bool
		if err := json.Unmarshal(rawStream, &stream); err != nil || stream == nil {
			return ChatCompletionRequest{}, newChatValidationError(
				"stream must be a boolean",
				"stream",
				"invalid_type",
			)
		}
		streaming = *stream
	}
	// stream_options 只允许用于流式请求，已知选项必须保持官方布尔类型。
	if rawStreamOptions, exists := fields["stream_options"]; exists {
		if !streaming {
			return ChatCompletionRequest{}, newChatValidationError(
				"stream_options is only supported for streaming requests",
				"stream_options",
				"unsupported_value",
			)
		}
		if err := validateChatCompletionStreamOptions(rawStreamOptions); err != nil {
			return ChatCompletionRequest{}, err
		}
	}

	// 5. 复用当前请求拥有的受限正文，完整保留未知字段和数字精度。
	normalizedBody := json.RawMessage(bytes.TrimSpace(body))
	return ChatCompletionRequest{body: normalizedBody, stream: streaming}, nil
}

// CreateChatCompletion 使用渠道 API Key 执行一次非流式聊天生成请求。
func (c *Client) CreateChatCompletion(
	ctx context.Context,
	channel provider.ResolvedChannel,
	requestBody ChatCompletionRequest,
) (json.RawMessage, error) {
	// 1. 只接受 OpenAI 渠道、非空凭据和由解析器构造的非流式请求。
	if channel.Channel.Provider != provider.KindOpenAI ||
		len(requestBody.body) == 0 ||
		requestBody.Streaming() {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	if channel.Credential == "" {
		return nil, &Error{Kind: ErrAuthentication}
	}

	// 2. 从受信渠道根地址构造固定 Chat Completions 端点。
	endpoint, err := apiEndpoint(channel.Channel.BaseURL, "chat/completions")
	if err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	upstreamRequest, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		endpoint,
		bytes.NewReader(requestBody.body),
	)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	// 只设置白名单头，不接收或复制任何下游请求头。
	upstreamRequest.Header.Set("Authorization", "Bearer "+channel.Credential)
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "application/json")
	upstreamRequest.Header.Set("User-Agent", c.userAgent)

	// 3. 只发送一次请求，不进行可能重复计费的自动重试。
	response, err := c.httpClient.Do(upstreamRequest)
	if err != nil {
		return nil, classifyRequestError(ctx, err)
	}
	if contextErr := requestContextError(ctx); contextErr != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return nil, contextErr
	}
	defer response.Body.Close()

	// 4. 非 200 状态复用安全上游错误分类，不代理错误正文。
	if response.StatusCode != http.StatusOK {
		return nil, readUpstreamError(ctx, response)
	}
	// 5. 完整缓冲受限响应，避免写出半截成功结果。
	body, err := readLimited(response.Body, maxChatCompletionResponseBytes)
	if err != nil {
		return nil, classifyBodyReadError(ctx, err)
	}
	if contextErr := requestContextError(ctx); contextErr != nil {
		return nil, contextErr
	}
	if err := validateChatCompletionResponse(body); err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}

	// 6. 返回当前调用拥有的原始 JSON，以保留扩展字段并避免大正文重复复制。
	return json.RawMessage(body), nil
}

// validateChatCompletionStreamOptions 校验流式选项对象和已知布尔字段。
func validateChatCompletionStreamOptions(rawOptions json.RawMessage) error {
	// 1. 使用严格对象解析拒绝 null、数组、尾随内容和重复字段。
	options, err := decodeJSONObjectFields(rawOptions)
	if err != nil {
		return newChatValidationError(
			"stream_options must be an object",
			"stream_options",
			"invalid_type",
		)
	}
	// 2. 官方已知选项必须是非 null 布尔值；未知字段保持透明。
	for _, optionName := range []string{"include_usage", "include_obfuscation"} {
		rawValue, exists := options[optionName]
		if !exists {
			continue
		}
		var value *bool
		if err := json.Unmarshal(rawValue, &value); err != nil || value == nil {
			return newChatValidationError(
				"stream_options fields must be boolean",
				"stream_options",
				"invalid_type",
			)
		}
	}
	return nil
}

// validateChatCompletionResponse 校验非流式成功响应的最低官方结构。
func validateChatCompletionResponse(body []byte) error {
	// 1. 响应必须是没有重复字段或尾随内容的单个对象。
	fields, err := decodeJSONObjectFields(body)
	if err != nil {
		return err
	}
	// 2. 核心标识字段必须存在且满足固定类型。
	id, idOK := requiredJSONString(fields, "id")
	object, objectOK := requiredJSONString(fields, "object")
	model, modelOK := requiredJSONString(fields, "model")
	if !idOK || id == "" || !objectOK || object != "chat.completion" || !modelOK || model == "" {
		return errors.New("invalid chat completion identity")
	}
	// 3. created 必须是非负整数。
	rawCreated, exists := fields["created"]
	if !exists {
		return errors.New("missing chat completion creation time")
	}
	var created int64
	if err := json.Unmarshal(rawCreated, &created); err != nil || created < 0 {
		return errors.New("invalid chat completion creation time")
	}
	// 4. choices 必须是非空数组，选项内部字段保持透明。
	rawChoices, exists := fields["choices"]
	if !exists {
		return errors.New("missing chat completion choices")
	}
	var choices []json.RawMessage
	if err := json.Unmarshal(rawChoices, &choices); err != nil || len(choices) == 0 {
		return errors.New("invalid chat completion choices")
	}
	return nil
}

// decodeJSONObjectFields 解析单个 JSON object 并保留每个字段的原始值。
func decodeJSONObjectFields(body []byte) (map[string]json.RawMessage, error) {
	// 1. 首个令牌必须是对象起始符。
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, ok := token.(json.Delim)
	if !ok || delimiter != '{' {
		return nil, errors.New("JSON value must be an object")
	}

	// 2. 逐字段解码 RawMessage，并拒绝重复键。
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errors.New("JSON object key must be a string")
		}
		if _, exists := fields[key]; exists {
			return nil, &duplicateJSONFieldError{Field: key}
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}

	// 3. 消费对象结束符，并要求剩余内容只有空白。
	closingToken, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	closingDelimiter, ok := closingToken.(json.Delim)
	if !ok || closingDelimiter != '}' {
		return nil, errors.New("JSON object is not closed")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing JSON")
		}
		return nil, err
	}
	return fields, nil
}

// requiredJSONString 读取存在且类型为字符串的顶层字段。
func requiredJSONString(fields map[string]json.RawMessage, name string) (string, bool) {
	// 缺失、null 或非字符串值都返回 false。
	rawValue, exists := fields[name]
	if !exists {
		return "", false
	}
	var value string
	if err := json.Unmarshal(rawValue, &value); err != nil {
		return "", false
	}
	return value, true
}

// nonEmptyJSONArray 判断原始 JSON 值是否为至少包含一个元素的数组。
func nonEmptyJSONArray(rawValue json.RawMessage) bool {
	// 顶层对象解析已经验证值语法，此处只读取数组起始符和首个元素存在性。
	decoder := json.NewDecoder(bytes.NewReader(rawValue))
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delimiter, ok := token.(json.Delim)
	return ok && delimiter == '[' && decoder.More()
}

// knownChatCompletionParam 判断字段名是否允许出现在公开错误的 param 中。
func knownChatCompletionParam(name string) bool {
	// 白名单只包含当前解析器显式校验的固定顶层字段。
	switch name {
	case "model", "messages", "stream", "stream_options":
		return true
	default:
		return false
	}
}

// newChatValidationError 构造不包含请求原文的字段校验错误。
func newChatValidationError(message, param, code string) *ChatCompletionValidationError {
	// 所有参数都来自固定协议分支，不使用调用方字段值。
	return &ChatCompletionValidationError{Message: message, Param: param, Code: code}
}
