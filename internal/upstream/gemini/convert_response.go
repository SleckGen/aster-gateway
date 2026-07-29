package gemini

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"time"
)

// Gemini 响应身份边界限制流式逐 Part 输出的重复字段放大。
const (
	// maxResponseIDBytes 是公共响应允许保留的最大 Gemini responseId 字节数。
	maxResponseIDBytes = 256
	// maxModelVersionBytes 是公共响应允许保留的最大模型版本字节数。
	maxModelVersionBytes = 128
)

// generateContentResponse 描述转换所需的 Gemini 响应字段。
type generateContentResponse struct {
	// Candidates 保存最多一个索引为零的候选。
	Candidates []candidate `json:"candidates"`
	// PromptFeedback 保存生成候选前的提示阻止原因。
	PromptFeedback *promptFeedback `json:"promptFeedback"`
	// UsageMetadata 保存可选累计令牌用量。
	UsageMetadata *UsageMetadata `json:"usageMetadata"`
	// ResponseID 是 Gemini 响应标识。
	ResponseID string `json:"responseId"`
	// ModelVersion 是 Gemini 实际响应模型版本。
	ModelVersion string `json:"modelVersion"`
}

// candidate 描述一个 Gemini 生成候选。
type candidate struct {
	// Content 保存可选模型内容；合法终态可以完全省略。
	Content *responseContent `json:"content"`
	// FinishReason 是 Gemini 的生成终止原因。
	FinishReason string `json:"finishReason"`
	// Index 是可选候选索引；缺失按 protobuf 零值处理。
	Index *int `json:"index"`
}

// responseContent 描述响应中的模型角色和原始 Part。
type responseContent struct {
	// Role 必须为 model。
	Role string `json:"role"`
	// Parts 保存尚待严格识别的原始 Part。
	Parts []json.RawMessage `json:"parts"`
}

// promptFeedback 描述生成前提示词阻止原因。
type promptFeedback struct {
	// BlockReason 是 Gemini 提示阻止枚举。
	BlockReason string `json:"blockReason"`
}

// openAICompletion 是转换后的 OpenAI Chat Completions 非流式响应。
type openAICompletion struct {
	// ID 沿用 Gemini 响应标识。
	ID string `json:"id"`
	// Object 固定为 chat.completion。
	Object string `json:"object"`
	// Created 是客户端时钟生成的 Unix 秒数。
	Created int64 `json:"created"`
	// Model 是 Gemini 实际响应模型版本。
	Model string `json:"model"`
	// Choices 当前只包含索引为零的单个候选。
	Choices []openAIChoice `json:"choices"`
	// Usage 保存可选令牌用量。
	Usage *openAIUsage `json:"usage,omitempty"`
}

// openAIChoice 描述一个 OpenAI 非流式候选。
type openAIChoice struct {
	// Index 固定为零。
	Index int `json:"index"`
	// Message 保存转换后的 assistant 消息。
	Message openAIMessage `json:"message"`
	// FinishReason 保存 OpenAI 兼容停止原因。
	FinishReason string `json:"finish_reason"`
}

// openAIMessage 描述转换后的 OpenAI assistant 消息。
type openAIMessage struct {
	// Role 固定为 assistant。
	Role string `json:"role"`
	// Content 保存拼接文本；无公开文本时为 null。
	Content *string `json:"content"`
	// ToolCalls 按 Gemini Part 顺序保存函数调用。
	ToolCalls []openAIToolCall `json:"tool_calls,omitempty"`
}

// openAIToolCall 描述一个 OpenAI 函数工具调用。
type openAIToolCall struct {
	// Index 仅在流式增量中出现。
	Index *int `json:"index,omitempty"`
	// ID 沿用 Gemini ID 或本地生成的稳定 ID。
	ID string `json:"id,omitempty"`
	// Type 固定为 function。
	Type string `json:"type,omitempty"`
	// Function 保存函数名与参数 JSON 字符串。
	Function openAIFunction `json:"function"`
	// ExtraContent 保存可选 Google Thought Signature 扩展。
	ExtraContent *openAIExtraContent `json:"extra_content,omitempty"`
}

// openAIFunction 描述 OpenAI 函数调用负载。
type openAIFunction struct {
	// Name 是函数名称。
	Name string `json:"name,omitempty"`
	// Arguments 是紧凑 JSON 参数字符串。
	Arguments string `json:"arguments"`
}

// openAIExtraContent 描述供应商兼容扩展。
type openAIExtraContent struct {
	// Google 保存 Google 专属字段。
	Google openAIGoogleExtra `json:"google"`
}

// openAIGoogleExtra 描述 Google OpenAI 兼容扩展。
type openAIGoogleExtra struct {
	// ThoughtSignature 是需由后续请求原位回传的思考签名。
	ThoughtSignature string `json:"thought_signature"`
}

// openAIUsage 描述 OpenAI 兼容累计令牌用量。
type openAIUsage struct {
	// PromptTokens 映射 promptTokenCount。
	PromptTokens int `json:"prompt_tokens"`
	// CompletionTokens 映射 candidatesTokenCount。
	CompletionTokens int `json:"completion_tokens"`
	// TotalTokens 沿用 totalTokenCount。
	TotalTokens int `json:"total_tokens"`
}

// ConvertGenerateContentResponse 严格解码并转换 Gemini 非流式响应。
func ConvertGenerateContentResponse(
	payload []byte,
	requestedModel string,
	now func() time.Time,
) ([]byte, error) {
	// 1. 整个成功正文必须是无重复字段的单个 JSON 对象。
	if _, err := decodeRawObject(payload); err != nil {
		return nil, invalidResponseError()
	}
	var response generateContentResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return nil, invalidResponseError()
	}
	if !validResponseIdentity(response.ResponseID, response.ModelVersion) {
		return nil, invalidResponseError()
	}
	if requestedModel != "" && !validModelName(requestedModel) {
		return nil, invalidResponseError()
	}
	created, err := unixNow(now)
	if err != nil {
		return nil, err
	}

	// 2. prompt block 与普通候选使用互斥终止路径。
	finishReason := ""
	message := openAIMessage{Role: "assistant"}
	if response.PromptFeedback != nil &&
		response.PromptFeedback.BlockReason != "" {
		if !validPromptBlockReason(response.PromptFeedback.BlockReason) ||
			validatePromptBlockCandidates(response.Candidates) != nil {
			return nil, invalidResponseError()
		}
		if len(response.Candidates) > 1 ||
			(len(response.Candidates) == 1 &&
				response.Candidates[0].Index != nil &&
				*response.Candidates[0].Index != 0) {
			return nil, invalidResponseError()
		}
		finishReason = "content_filter"
	} else {
		// 3. 普通响应只接受唯一索引为零的候选。
		if len(response.Candidates) != 1 ||
			(response.Candidates[0].Index != nil &&
				*response.Candidates[0].Index != 0) {
			return nil, invalidResponseError()
		}
		convertedMessage, mappedReason, convertErr := convertCandidate(
			response.Candidates[0],
			response.ResponseID,
		)
		if convertErr != nil {
			return nil, convertErr
		}
		message = convertedMessage
		finishReason = mappedReason
	}

	// 4. 用量对象可省略，出现时按 protobuf 标量零值语义转换。
	var usage *openAIUsage
	if response.UsageMetadata != nil {
		convertedUsage, usageErr := convertUsageSnapshot(*response.UsageMetadata)
		if usageErr != nil {
			return nil, usageErr
		}
		usage = &convertedUsage
	}

	// 5. 构造稳定 OpenAI 响应，不把 requestedModel 覆盖到实际版本。
	completion := openAICompletion{
		ID:      response.ResponseID,
		Object:  "chat.completion",
		Created: created,
		Model:   response.ModelVersion,
		Choices: []openAIChoice{{
			Index:        0,
			Message:      message,
			FinishReason: finishReason,
		}},
		Usage: usage,
	}
	encoded, err := json.Marshal(completion)
	if err != nil {
		return nil, invalidResponseError()
	}
	return encoded, nil
}

// validResponseIdentity 校验会在公共响应中重复输出的 Gemini 身份字段。
func validResponseIdentity(responseID string, modelVersion string) bool {
	// 1. 两个字段必须非空、无外围空白且处于固定字节上限内。
	return responseID != "" &&
		len(responseID) <= maxResponseIDBytes &&
		strings.TrimSpace(responseID) == responseID &&
		modelVersion != "" &&
		len(modelVersion) <= maxModelVersionBytes &&
		strings.TrimSpace(modelVersion) == modelVersion
}

// unixNow 调用注入时钟并返回 OpenAI created 使用的 Unix 秒数。
func unixNow(now func() time.Time) (int64, error) {
	// 1. 未注入时钟时使用标准库当前时间。
	if now == nil {
		now = time.Now
	}

	// 2. OpenAI created 字段不接受 Unix 纪元之前的时间。
	created := now().Unix()
	if created < 0 {
		return 0, invalidResponseError()
	}
	return created, nil
}

// convertCandidate 转换唯一普通候选及其终止原因。
func convertCandidate(
	source candidate,
	responseID string,
) (openAIMessage, string, error) {
	// 1. 先映射终止原因；所有合法终态都允许缺失内容。
	finishReason, err := mapFinishReason(source.FinishReason)
	if err != nil {
		return openAIMessage{}, "", err
	}
	message := openAIMessage{Role: "assistant"}
	if source.Content == nil {
		return message, finishReason, nil
	}
	if source.Content.Role != "model" {
		return openAIMessage{}, "", invalidResponseError()
	}

	// 2. 按 Part 顺序拼接公开文本并转换函数调用。
	var text strings.Builder
	hasText := false
	// functionSeen 表示已经遇到首个函数调用，防止后续文本在 OpenAI 分离字段中被重排。
	functionSeen := false
	toolCalls := make([]openAIToolCall, 0)
	toolIDs := make(map[string]struct{})
	// toolArgumentBytes 限制一条响应全部函数参数的累计大小。
	toolArgumentBytes := 0
	for partIndex, rawPart := range source.Content.Parts {
		convertedText, toolCall, ignored, convertErr := convertResponsePart(
			rawPart,
			responseID,
			partIndex,
		)
		if convertErr != nil {
			return openAIMessage{}, "", convertErr
		}
		if ignored {
			continue
		}
		if toolCall != nil {
			argumentsBytes := len(toolCall.Function.Arguments)
			if argumentsBytes > maxFunctionArgumentsBytes ||
				argumentsBytes >
					maxTotalFunctionArgumentsBytes-toolArgumentBytes {
				return openAIMessage{}, "", invalidResponseError()
			}
			if _, duplicate := toolIDs[toolCall.ID]; duplicate {
				return openAIMessage{}, "", invalidResponseError()
			}
			toolArgumentBytes += argumentsBytes
			toolIDs[toolCall.ID] = struct{}{}
			toolCalls = append(toolCalls, *toolCall)
			functionSeen = true
			continue
		}
		if functionSeen {
			return openAIMessage{}, "", invalidResponseError()
		}
		hasText = true
		text.WriteString(convertedText)
	}

	// 3. STOP 携带函数调用时使用 OpenAI tool_calls 停止原因。
	if finishReason == "stop" && len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}
	if hasText {
		value := text.String()
		message.Content = &value
	}
	message.ToolCalls = toolCalls
	return message, finishReason, nil
}

// convertResponsePart 严格识别一个 Gemini 响应 Part。
func convertResponsePart(
	rawPart json.RawMessage,
	responseID string,
	partIndex int,
) (string, *openAIToolCall, bool, error) {
	// 1. Part 必须是无重复字段的对象，且只能使用已支持字段。
	fields, err := decodeRawObject(rawPart)
	if err != nil {
		return "", nil, false, invalidResponseError()
	}
	for fieldName := range fields {
		switch fieldName {
		case "text", "thought", "thoughtSignature", "functionCall":
		default:
			return "", nil, false, invalidResponseError()
		}
	}

	// 2. 任意 Part 上出现的签名都必须先通过统一类型与资源校验。
	signature := ""
	if rawSignature, exists := fields["thoughtSignature"]; exists {
		if err := json.Unmarshal(rawSignature, &signature); err != nil ||
			signature == "" ||
			len(signature) > 64<<10 {
			return "", nil, false, invalidResponseError()
		}
	}

	// 3. thought Part 只允许文本负载并且完全不向下游公开。
	thought := false
	if rawThought, exists := fields["thought"]; exists {
		if err := json.Unmarshal(rawThought, &thought); err != nil {
			return "", nil, false, invalidResponseError()
		}
	}
	_, hasText := fields["text"]
	_, hasFunctionCall := fields["functionCall"]
	if thought {
		if !hasText || hasFunctionCall {
			return "", nil, false, invalidResponseError()
		}
		var ignoredText string
		if err := json.Unmarshal(fields["text"], &ignoredText); err != nil {
			return "", nil, false, invalidResponseError()
		}
		return "", nil, true, nil
	}

	// 4. 普通 Part 必须恰好包含文本或函数调用之一。
	if hasText == hasFunctionCall {
		return "", nil, false, invalidResponseError()
	}
	if hasText {
		var text string
		if err := json.Unmarshal(fields["text"], &text); err != nil {
			return "", nil, false, invalidResponseError()
		}
		// 非函数文本签名没有可回传扩展，本阶段按设计忽略。
		return text, nil, false, nil
	}

	// 5. 函数调用参数缺失时按官方 Optional 语义使用空对象。
	functionFields, err := decodeRawObject(fields["functionCall"])
	if err != nil {
		return "", nil, false, invalidResponseError()
	}
	for fieldName := range functionFields {
		switch fieldName {
		case "id", "name", "args":
		default:
			return "", nil, false, invalidResponseError()
		}
	}
	var functionCall FunctionCall
	if err := json.Unmarshal(fields["functionCall"], &functionCall); err != nil ||
		!validFunctionName(functionCall.Name) {
		return "", nil, false, invalidResponseError()
	}
	rawArguments := functionFields["args"]
	if rawArguments == nil {
		rawArguments = json.RawMessage(`{}`)
	}
	arguments, err := compactJSONObject(rawArguments)
	if err != nil {
		return "", nil, false, invalidResponseError()
	}
	callID := functionCall.ID
	if callID == "" {
		callID = stableFunctionCallID(responseID, 0, partIndex)
	} else if !validFunctionCallID(callID) {
		return "", nil, false, invalidResponseError()
	}

	// 6. Thought Signature 仅附着到它原本所属的函数调用。
	var extraContent *openAIExtraContent
	if signature != "" {
		extraContent = &openAIExtraContent{
			Google: openAIGoogleExtra{ThoughtSignature: signature},
		}
	}
	return "", &openAIToolCall{
		ID:   callID,
		Type: "function",
		Function: openAIFunction{
			Name:      functionCall.Name,
			Arguments: string(arguments),
		},
		ExtraContent: extraContent,
	}, false, nil
}

// stableFunctionCallID 生成不包含凭据或正文的稳定本地调用标识。
func stableFunctionCallID(responseID string, candidateIndex int, partIndex int) string {
	// 1. 固定分隔格式避免不同索引组合产生连接歧义。
	digest := sha256.Sum256([]byte(
		responseID + "\x00" +
			strconvItoa(candidateIndex) + "\x00" +
			strconvItoa(partIndex),
	))

	// 2. 截取 96 位摘要，在保持稳定的同时限制公共标识长度。
	return "call_" + hex.EncodeToString(digest[:12])
}

// strconvItoa 把非负内部索引转换为十进制字符串。
func strconvItoa(value int) string {
	// 1. 索引只来自受限数组位置，使用标准库格式化不会接触上游正文。
	if value == 0 {
		return "0"
	}
	var digits [20]byte
	position := len(digits)
	for value > 0 {
		position--
		digits[position] = byte('0' + value%10)
		value /= 10
	}
	return string(digits[position:])
}

// mapFinishReason 把完整已知 Gemini 枚举映射为 OpenAI 停止原因。
func mapFinishReason(reason string) (string, error) {
	// 1. 只把语义可诚实表达的官方枚举映射到公共响应。
	switch reason {
	case "STOP":
		return "stop", nil
	case "MAX_TOKENS":
		return "length", nil
	case "SAFETY",
		"RECITATION",
		"LANGUAGE",
		"BLOCKLIST",
		"PROHIBITED_CONTENT",
		"SPII",
		"IMAGE_SAFETY",
		"IMAGE_PROHIBITED_CONTENT",
		"IMAGE_RECITATION",
		"ESCALATION":
		return "content_filter", nil
	case "FINISH_REASON_UNSPECIFIED",
		"OTHER",
		"MALFORMED_FUNCTION_CALL",
		"UNEXPECTED_TOOL_CALL",
		"TOO_MANY_TOOL_CALLS",
		"MISSING_THOUGHT_SIGNATURE",
		"MALFORMED_RESPONSE",
		"NO_IMAGE",
		"IMAGE_OTHER":
		return "", invalidResponseError()
	default:
		return "", invalidResponseError()
	}
}

// validPromptBlockReason 判断提示阻止枚举是否属于当前官方集合。
func validPromptBlockReason(reason string) bool {
	// 1. 未指定、空值和未来未知枚举不能充当合法终止状态。
	switch reason {
	case "SAFETY", "OTHER", "BLOCKLIST", "PROHIBITED_CONTENT", "IMAGE_SAFETY":
		return true
	default:
		return false
	}
}

// validatePromptBlockCandidates 严格校验 prompt block 的可选空候选形状。
func validatePromptBlockCandidates(candidates []candidate) error {
	// 1. prompt block 最多携带一个索引为零且没有另一终止原因的空候选。
	if len(candidates) > 1 {
		return invalidResponseError()
	}
	for _, current := range candidates {
		if (current.Index != nil && *current.Index != 0) ||
			current.FinishReason != "" {
			return invalidResponseError()
		}
		if current.Content == nil {
			continue
		}
		if current.Content.Role != "model" ||
			len(current.Content.Parts) != 0 {
			return invalidResponseError()
		}
	}
	return nil
}

// validFunctionCallID 判断上游调用 ID 是否可安全暴露给 OpenAI 客户端。
func validFunctionCallID(value string) bool {
	// 1. ID 必须非空、长度受限且没有外围空白。
	if value == "" || len(value) > 256 || strings.TrimSpace(value) != value {
		return false
	}

	// 2. 只接受可打印非空白 ASCII，拒绝控制字符和隐形 Unicode。
	for index := 0; index < len(value); index++ {
		if value[index] < 0x21 || value[index] > 0x7e {
			return false
		}
	}
	return true
}

// convertUsageSnapshot 校验完整累计用量并生成 OpenAI 用量。
func convertUsageSnapshot(metadata UsageMetadata) (openAIUsage, error) {
	// 1. 缺失 protobuf 标量按零值处理，出现值必须可装入平台 int。
	prompt, err := optionalUsageCount(metadata.PromptTokenCount)
	if err != nil {
		return openAIUsage{}, err
	}
	completion, err := optionalUsageCount(metadata.CandidatesTokenCount)
	if err != nil {
		return openAIUsage{}, err
	}
	total, err := optionalUsageCount(metadata.TotalTokenCount)
	if err != nil {
		return openAIUsage{}, err
	}

	// 2. total 沿用上游值，但不能小于公开提示与候选令牌之和。
	if prompt > math.MaxInt-completion || total < prompt+completion {
		return openAIUsage{}, invalidResponseError()
	}
	return openAIUsage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
	}, nil
}

// optionalUsageCount 把缺失标量转为 protobuf JSON 零值并校验范围。
func optionalUsageCount(value *int64) (int, error) {
	// 1. nil 表示上游省略默认零标量。
	if value == nil {
		return 0, nil
	}
	if *value < 0 || uint64(*value) > uint64(math.MaxInt) {
		return 0, invalidResponseError()
	}
	return int(*value), nil
}

// invalidResponseError 构造不携带上游内容的稳定响应错误。
func invalidResponseError() error {
	// 1. 每次返回独立错误值，供客户端附加安全元数据。
	return &Error{Kind: ErrInvalidResponse}
}
