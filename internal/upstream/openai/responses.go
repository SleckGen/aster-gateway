package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"

	"aster-gateway/internal/provider"
)

// Responses API 正文边界限制单次请求和完整非流式响应的内存占用。
const (
	// MaxResponseRequestBytes 是下游 Responses 创建请求允许的最大字节数。
	MaxResponseRequestBytes int64 = 16 << 20
	// maxResponseResponseBytes 是上游非流式 Responses 成功响应允许的最大字节数。
	maxResponseResponseBytes int64 = 16 << 20
)

// ResponseRequest 保存已经完成网关控制字段校验的原始 Responses JSON 请求。
type ResponseRequest struct {
	// body 保留官方字段、未来扩展字段、字段顺序和大整数文本。
	body json.RawMessage
	// stream 表示上游应返回语义化 Server-Sent Events。
	stream bool
	// maxOutputTokens 是调用方声明的可选最大输出令牌数。
	maxOutputTokens *int64
	// model 是调用方提供的可选上游模型名。
	model string
}

// ResponseValidationError 描述可以安全公开的 Responses 请求字段错误。
type ResponseValidationError struct {
	// Message 是不包含请求正文或字段值的固定错误说明。
	Message string
	// Param 是错误关联的已知顶层字段；空值表示整个正文。
	Param string
	// Code 是兼容客户端用于稳定分支判断的错误码。
	Code string
}

// Error 实现 error 接口并只返回固定的安全说明。
func (e *ResponseValidationError) Error() string {
	// Message 只由协议解析器内部的固定分支构造。
	return e.Message
}

// Streaming 返回请求是否明确要求 Responses SSE 流。
func (r ResponseRequest) Streaming() bool {
	// stream 只能由完成严格布尔校验的解析函数设置。
	return r.stream
}

// MaxOutputTokens 返回请求声明的可选最大输出令牌数副本。
func (r ResponseRequest) MaxOutputTokens() *int64 {
	// 返回副本，防止调用方修改解析后请求的内部状态。
	if r.maxOutputTokens == nil {
		return nil
	}
	value := *r.maxOutputTokens
	return &value
}

// Model 返回请求中可识别的上游模型名。
func (r ResponseRequest) Model() string {
	// 模型缺失时保持空值，由上游现有协议校验决定请求结果。
	return r.model
}

// ParseResponseRequest 校验会影响网关控制流的 Responses 请求字段。
func ParseResponseRequest(body []byte) (ResponseRequest, error) {
	// 1. 解析单个顶层对象，并拒绝重复字段和尾随 JSON。
	fields, err := decodeJSONObjectFields(body)
	if err != nil {
		var duplicateErr *duplicateJSONFieldError
		if errors.As(err, &duplicateErr) {
			// duplicateParam 只公开固定协议字段，避免反射调用方控制的未知字段名。
			duplicateParam := ""
			if knownResponseParam(duplicateErr.Field) {
				duplicateParam = duplicateErr.Field
			}
			return ResponseRequest{}, newResponseValidationError(
				"request body contains a duplicate field",
				duplicateParam,
				"invalid_request",
			)
		}
		return ResponseRequest{}, newResponseValidationError(
			"request body must be a single JSON object",
			"",
			"invalid_request",
		)
	}

	// 2. stream 可以省略或使用严格布尔值，并决定后续响应模式。
	streaming := false
	if rawStream, exists := fields["stream"]; exists {
		var stream *bool
		if err := json.Unmarshal(rawStream, &stream); err != nil || stream == nil {
			return ResponseRequest{}, newResponseValidationError(
				"stream must be a boolean",
				"stream",
				"invalid_type",
			)
		}
		streaming = *stream
	}

	// 3. stream_options 只允许用于流式请求，并校验当前已知布尔字段。
	if rawStreamOptions, exists := fields["stream_options"]; exists {
		if !streaming {
			return ResponseRequest{}, newResponseValidationError(
				"stream_options is only supported for streaming requests",
				"stream_options",
				"unsupported_value",
			)
		}
		if err := validateResponseStreamOptions(rawStreamOptions); err != nil {
			return ResponseRequest{}, err
		}
	}
	// 4. 可选输出上限必须使用正整数，供额度预留在调用上游前使用。
	var maxOutputTokens *int64
	if rawMaxOutput, exists := fields["max_output_tokens"]; exists {
		var value *int64
		if err := json.Unmarshal(rawMaxOutput, &value); err != nil || value == nil || *value < 1 {
			return ResponseRequest{}, newResponseValidationError(
				"max_output_tokens must be a positive integer",
				"max_output_tokens",
				"invalid_value",
			)
		}
		maxOutputTokens = value
	}
	// model 只在类型正确且非空时作为结算元数据；原有透明转发契约保持不变。
	model, _ := requiredJSONString(fields, "model")
	model = strings.TrimSpace(model)

	// 5. 复用当前受限正文而不重建 DTO，使其他字段继续由上游协议校验。
	normalizedBody := json.RawMessage(bytes.TrimSpace(body))
	return ResponseRequest{
		body:            normalizedBody,
		stream:          streaming,
		maxOutputTokens: maxOutputTokens,
		model:           model,
	}, nil
}

// CreateResponse 使用渠道 API Key 执行一次非流式 Responses 创建请求。
func (c *Client) CreateResponse(
	ctx context.Context,
	channel provider.ResolvedChannel,
	requestBody ResponseRequest,
) (json.RawMessage, error) {
	// 1. 只接受 OpenAI 渠道、非空凭据和解析器构造的非流式请求。
	if channel.Channel.Provider != provider.KindOpenAI ||
		len(requestBody.body) == 0 ||
		requestBody.Streaming() {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	if channel.Credential == "" {
		return nil, &Error{Kind: ErrAuthentication}
	}

	// 2. 从受信渠道根地址构造固定 Responses 创建端点。
	endpoint, err := apiEndpoint(channel.Channel.BaseURL, "responses")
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
	// 只设置协议所需白名单头，不复制任何下游请求头。
	upstreamRequest.Header.Set("Authorization", "Bearer "+channel.Credential)
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "application/json")
	upstreamRequest.Header.Set("User-Agent", c.userAgent)

	// 3. 只发送一次请求，避免自动重试造成重复生成、工具调用或计费。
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

	// 4. 非成功状态复用受限且脱敏的上游错误分类。
	if response.StatusCode != http.StatusOK {
		return nil, readUpstreamError(ctx, response)
	}

	// 5. 完整缓冲受限成功正文并验证最低 Response 对象契约。
	body, err := readLimited(response.Body, maxResponseResponseBytes)
	if err != nil {
		return nil, classifyBodyReadError(ctx, err)
	}
	if contextErr := requestContextError(ctx); contextErr != nil {
		return nil, contextErr
	}
	if err := validateResponseObject(body); err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}

	// 6. 返回原始 JSON，保留工具、推理、用量和未来扩展字段。
	return json.RawMessage(body), nil
}

// validateResponseStreamOptions 校验流式选项对象和当前已知布尔字段。
func validateResponseStreamOptions(rawOptions json.RawMessage) error {
	// 1. 使用严格对象解析拒绝 null、数组、尾随内容和重复字段。
	options, err := decodeJSONObjectFields(rawOptions)
	if err != nil {
		return newResponseValidationError(
			"stream_options must be an object",
			"stream_options",
			"invalid_type",
		)
	}

	// 2. 官方已知选项必须是非 null 布尔值，未知字段保持透明。
	if rawValue, exists := options["include_obfuscation"]; exists {
		var includeObfuscation *bool
		if err := json.Unmarshal(rawValue, &includeObfuscation); err != nil ||
			includeObfuscation == nil {
			return newResponseValidationError(
				"stream_options fields must be boolean",
				"stream_options",
				"invalid_type",
			)
		}
	}
	return nil
}

// validateResponseObject 校验 Responses 成功对象的稳定最低结构。
func validateResponseObject(body []byte) error {
	// 1. 响应必须是单个没有重复字段或尾随内容的 JSON object。
	fields, err := decodeJSONObjectFields(body)
	if err != nil {
		return err
	}

	// 2. 核心身份字段必须存在并满足官方固定类型。
	id, idOK := requiredJSONString(fields, "id")
	object, objectOK := requiredJSONString(fields, "object")
	model, modelOK := requiredJSONString(fields, "model")
	if !idOK ||
		strings.TrimSpace(id) == "" ||
		!objectOK ||
		object != "response" ||
		!modelOK ||
		strings.TrimSpace(model) == "" {
		return errors.New("invalid response identity")
	}

	// 3. created_at 必须是有限的非负 JSON 数值。
	rawCreatedAt, createdAtExists := fields["created_at"]
	if !createdAtExists {
		return errors.New("missing response creation time")
	}
	trimmedCreatedAt := bytes.TrimSpace(rawCreatedAt)
	if len(trimmedCreatedAt) == 0 ||
		(trimmedCreatedAt[0] != '-' &&
			(trimmedCreatedAt[0] < '0' || trimmedCreatedAt[0] > '9')) {
		return errors.New("invalid response creation time")
	}
	var createdAt json.Number
	if err := json.Unmarshal(rawCreatedAt, &createdAt); err != nil {
		return errors.New("invalid response creation time")
	}
	createdAtValue, err := createdAt.Float64()
	if err != nil ||
		createdAtValue < 0 ||
		math.IsInf(createdAtValue, 0) ||
		math.IsNaN(createdAtValue) {
		return errors.New("invalid response creation time")
	}

	// 4. output 必须是数组，但允许排队、处理中或无文本输出时为空。
	rawOutput, outputExists := fields["output"]
	if !outputExists ||
		len(bytes.TrimSpace(rawOutput)) == 0 ||
		bytes.TrimSpace(rawOutput)[0] != '[' {
		return errors.New("invalid response output")
	}
	var output []json.RawMessage
	if err := json.Unmarshal(rawOutput, &output); err != nil {
		return errors.New("invalid response output")
	}
	return nil
}

// knownResponseParam 判断字段名是否可以出现在公开校验错误中。
func knownResponseParam(name string) bool {
	// 白名单只包含官方稳定且可能影响请求模式的顶层字段。
	switch name {
	case "model", "input", "max_output_tokens", "stream", "stream_options":
		return true
	default:
		return false
	}
}

// newResponseValidationError 构造不包含调用方原始值的字段校验错误。
func newResponseValidationError(message, param, code string) *ResponseValidationError {
	// 所有参数都来自固定协议分支，不拼接请求正文或字段值。
	return &ResponseValidationError{Message: message, Param: param, Code: code}
}
