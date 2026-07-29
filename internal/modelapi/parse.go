package modelapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"sort"
	"strings"
)

// JSON 结构边界限制任意工具参数或 Schema 的递归深度。
const (
	// maxJSONDepth 防止异常深层 JSON 在重复字段检查阶段耗尽调用栈。
	maxJSONDepth = 256
	// maxThoughtSignatureBytes 限制单个 Google 思考签名的原始字节数。
	maxThoughtSignatureBytes = 64 << 10
)

// 严格 JSON 检查使用的固定内部错误不会包含输入内容。
var (
	// errDuplicateJSONObjectField 表示任意对象层级出现重复键。
	errDuplicateJSONObjectField = errors.New("duplicate JSON object field")
	// errJSONDepthExceeded 表示 JSON 嵌套深度超过安全上限。
	errJSONDepthExceeded = errors.New("JSON nesting depth exceeded")
)

// ParseChatCompletionRequest 严格解析并规范化 OpenAI Chat Completions 请求。
func ParseChatCompletionRequest(body []byte) (ChatRequest, error) {
	// 1. 顶层必须是单个 JSON 对象，并拒绝直接重复字段和尾随内容。
	fields, err := decodeJSONObject(body, "", true)
	if err != nil {
		return ChatRequest{}, err
	}
	// 2. 先拒绝未知和无法无损转换的顶层字段。
	if err := validateTopLevelFields(fields); err != nil {
		return ChatRequest{}, err
	}

	// 3. model 必须存在，规范化时去除首尾空白。
	rawModel, modelExists := fields["model"]
	if !modelExists {
		return ChatRequest{}, newConversionError(
			ConversionCodeMissingRequired,
			"model",
			"model is required",
		)
	}
	model, err := decodeNonEmptyString(rawModel, "model", "model must be a non-empty string")
	if err != nil {
		return ChatRequest{}, err
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return ChatRequest{}, newConversionError(
			ConversionCodeUnsupportedValue,
			"model",
			"model must be a non-empty string",
		)
	}

	// 4. 两个 token 字段必须且只能提供一个，并规范化为正整数。
	maxTokens, err := parseMaxTokens(fields)
	if err != nil {
		return ChatRequest{}, err
	}

	// 5. messages 必须包含至少一条真实对话消息。
	rawMessages, messagesExist := fields["messages"]
	if !messagesExist {
		return ChatRequest{}, newConversionError(
			ConversionCodeMissingRequired,
			"messages",
			"messages is required",
		)
	}
	messages, err := parseMessages(rawMessages)
	if err != nil {
		return ChatRequest{}, err
	}

	// 6. 解析流式、采样、停止序列和单结果约束。
	streaming, includeUsage, err := parseStreamingOptions(fields)
	if err != nil {
		return ChatRequest{}, err
	}
	temperature, err := parseOptionalUnitInterval(fields, "temperature")
	if err != nil {
		return ChatRequest{}, err
	}
	topP, err := parseOptionalUnitInterval(fields, "top_p")
	if err != nil {
		return ChatRequest{}, err
	}
	stopSequences, err := parseStopSequences(fields)
	if err != nil {
		return ChatRequest{}, err
	}
	if err := validateSingleChoice(fields); err != nil {
		return ChatRequest{}, err
	}

	// 7. 工具定义、选择策略和并行开关形成一个一致的规范化集合。
	tools, err := parseTools(fields)
	if err != nil {
		return ChatRequest{}, err
	}
	toolChoice, err := parseToolChoice(fields, tools)
	if err != nil {
		return ChatRequest{}, err
	}
	parallelToolCalls, err := parseParallelToolCalls(fields, tools, toolChoice)
	if err != nil {
		return ChatRequest{}, err
	}

	// 8. 返回不持有输入 body 切片的规范化请求。
	return ChatRequest{
		Model:             model,
		Messages:          messages,
		MaxTokens:         maxTokens,
		Stream:            streaming,
		IncludeUsage:      includeUsage,
		Temperature:       temperature,
		TopP:              topP,
		StopSequences:     stopSequences,
		Tools:             tools,
		ToolChoice:        toolChoice,
		ParallelToolCalls: parallelToolCalls,
	}, nil
}

// validateTopLevelFields 校验允许字段、明确不支持字段和 metadata 空对象语义。
func validateTopLevelFields(fields map[string]json.RawMessage) error {
	// 1. 稳定排序字段名，保证包含多个问题时错误选择不依赖 map 遍历顺序。
	fieldNames := sortedJSONFieldNames(fields)
	for _, fieldName := range fieldNames {
		// 2. 当前规范化层只接受设计稿明确列出的顶层字段。
		switch fieldName {
		case "model",
			"messages",
			"max_completion_tokens",
			"max_tokens",
			"stream",
			"stream_options",
			"temperature",
			"top_p",
			"stop",
			"n",
			"tools",
			"tool_choice",
			"parallel_tool_calls":
			continue
		case "metadata":
			// metadata 只有 null 或空对象没有需要转换的语义。
			if err := validateEmptyMetadata(fields[fieldName]); err != nil {
				return err
			}
			continue
		case "logprobs",
			"top_logprobs",
			"audio",
			"modalities",
			"response_format",
			"prediction",
			"web_search_options",
			"service_tier":
			// 显式 null 表示调用方没有启用该语义，其他值必须拒绝。
			if isJSONNull(fields[fieldName]) {
				continue
			}
			return newConversionError(
				ConversionCodeUnsupportedValue,
				fieldName,
				"request field is not supported by the selected provider",
			)
		default:
			// 未知字段名来自调用方，因此不会反射进 Param 或 Message。
			return newConversionError(
				ConversionCodeUnknownField,
				"",
				"request contains an unsupported field",
			)
		}
	}
	return nil
}

// validateEmptyMetadata 只允许省略语义的 null 或空 metadata 对象。
func validateEmptyMetadata(rawValue json.RawMessage) error {
	// 1. null 与字段省略具有相同语义，可以安全接受。
	if isJSONNull(rawValue) {
		return nil
	}
	// 2. 非 null 值必须是没有任何成员的对象。
	fields, err := decodeJSONObject(rawValue, "metadata", false)
	if err != nil {
		return err
	}
	if len(fields) != 0 {
		return newConversionError(
			ConversionCodeUnsupportedValue,
			"metadata",
			"non-empty metadata is not supported by the selected provider",
		)
	}
	return nil
}

// parseMaxTokens 规范化两个互斥的 token 上限字段。
func parseMaxTokens(fields map[string]json.RawMessage) (int64, error) {
	// 1. 分别读取新旧两个兼容字段的存在状态。
	rawCompletionTokens, completionExists := fields["max_completion_tokens"]
	rawLegacyTokens, legacyExists := fields["max_tokens"]
	if completionExists == legacyExists {
		// 两者同时存在和两者同时缺失都无法形成唯一上限。
		code := ConversionCodeUnsupportedValue
		message := "max_completion_tokens and max_tokens are mutually exclusive"
		if !completionExists {
			code = ConversionCodeMissingRequired
			message = "one of max_completion_tokens or max_tokens is required"
		}
		return 0, newConversionError(code, "max_completion_tokens", message)
	}
	// 2. 选择唯一存在的字段并保留对应固定参数名。
	paramName := "max_completion_tokens"
	rawValue := rawCompletionTokens
	if legacyExists {
		paramName = "max_tokens"
		rawValue = rawLegacyTokens
	}
	// 3. JSON 数值必须能够无损解码为正 int64。
	var value int64
	if err := json.Unmarshal(rawValue, &value); err != nil {
		return 0, newConversionError(
			ConversionCodeInvalidType,
			paramName,
			"token limit must be a positive integer",
		)
	}
	if value <= 0 {
		return 0, newConversionError(
			ConversionCodeUnsupportedValue,
			paramName,
			"token limit must be a positive integer",
		)
	}
	return value, nil
}

// parseMessages 解析消息并验证系统指令位置和工具调用关联。
func parseMessages(rawValue json.RawMessage) ([]Message, error) {
	// 1. messages 必须是非空数组。
	rawMessages, err := decodeJSONArray(rawValue, "messages", false)
	if err != nil {
		return nil, err
	}
	// messages 预分配最终消息数量，且不会与请求原始切片共享元素。
	messages := make([]Message, 0, len(rawMessages))
	// dialogStarted 标识是否已经看到 user、assistant 或 tool 消息。
	dialogStarted := false
	// dialogMessageCount 统计提升系统指令后仍会发送给供应商的消息数。
	dialogMessageCount := 0
	// knownToolCalls 保存历史 assistant 消息已经声明的工具调用。
	knownToolCalls := make(map[string]struct{})
	// pendingToolCalls 保存最近一条 assistant 消息仍等待紧邻结果的工具调用。
	pendingToolCalls := make(map[string]struct{})

	for _, rawMessage := range rawMessages {
		// 2. 每个元素独立完成角色相关的严格结构解析。
		message, parseErr := parseMessage(rawMessage)
		if parseErr != nil {
			return nil, parseErr
		}
		// 3. assistant 的工具调用之后只能连续出现对应 tool 消息，不能插入其他角色。
		if len(pendingToolCalls) > 0 && message.Role != RoleTool {
			return nil, invalidToolResultOrderError()
		}
		switch message.Role {
		case RoleSystem, RoleDeveloper:
			// 系统类消息只能连续出现在对话开头。
			if dialogStarted {
				return nil, newConversionError(
					ConversionCodeUnsupportedValue,
					"messages",
					"system and developer messages must appear before the conversation",
				)
			}
		default:
			dialogStarted = true
			dialogMessageCount++
		}

		// 4. assistant 工具调用 ID 在完整历史中必须唯一，并形成当前待完成集合。
		for _, toolCall := range message.ToolCalls {
			if _, exists := knownToolCalls[toolCall.ID]; exists {
				return nil, newConversionError(
					ConversionCodeUnsupportedValue,
					"messages",
					"tool call identifiers must be unique",
				)
			}
			knownToolCalls[toolCall.ID] = struct{}{}
			pendingToolCalls[toolCall.ID] = struct{}{}
		}
		if message.Role == RoleTool {
			// 5. 每个结果必须属于最近一条 assistant 消息且只能消费一次。
			if _, exists := pendingToolCalls[message.ToolCallID]; !exists {
				return nil, invalidToolResultOrderError()
			}
			delete(pendingToolCalls, message.ToolCallID)
		}
		messages = append(messages, message)
	}
	// 6. 每组并行工具调用必须在请求内由紧邻的连续结果完整响应。
	if len(pendingToolCalls) > 0 {
		return nil, invalidToolResultOrderError()
	}

	// 7. 只有系统指令而没有真实对话无法形成 Anthropic Messages 请求。
	if dialogMessageCount == 0 {
		return nil, newConversionError(
			ConversionCodeUnsupportedValue,
			"messages",
			"messages must contain at least one conversation message",
		)
	}
	return messages, nil
}

// invalidToolResultOrderError 返回不包含工具标识的固定顺序错误。
func invalidToolResultOrderError() *ConversionError {
	// 1. 工具 ID 来自调用方，因此错误只描述目标协议要求的固定顺序。
	return newConversionError(
		ConversionCodeUnsupportedValue,
		"messages",
		"tool results must immediately and completely follow the assistant tool calls",
	)
}

// parseMessage 解析一条角色相关的 OpenAI 消息。
func parseMessage(rawValue json.RawMessage) (Message, error) {
	// 1. 消息必须是没有直接重复字段的对象。
	fields, err := decodeJSONObject(rawValue, "messages", false)
	if err != nil {
		return Message{}, err
	}
	// 2. role 必须是受支持的固定字符串。
	rawRole, roleExists := fields["role"]
	if !roleExists {
		return Message{}, newConversionError(
			ConversionCodeMissingRequired,
			"messages",
			"message role is required",
		)
	}
	roleValue, err := decodeNonEmptyString(rawRole, "messages", "message role must be a string")
	if err != nil {
		return Message{}, err
	}
	role := MessageRole(roleValue)
	switch role {
	case RoleSystem, RoleDeveloper, RoleUser, RoleAssistant, RoleTool:
	default:
		return Message{}, newConversionError(
			ConversionCodeUnsupportedValue,
			"messages",
			"message role is not supported by the selected provider",
		)
	}
	// 3. 按角色拒绝无法转换的额外字段。
	for _, fieldName := range sortedJSONFieldNames(fields) {
		if !messageFieldAllowed(role, fieldName) {
			return Message{}, newConversionError(
				ConversionCodeUnknownField,
				"messages",
				"message contains an unsupported field",
			)
		}
	}

	// 4. 每种角色使用自己的内容和工具约束。
	rawContent, contentExists := fields["content"]
	switch role {
	case RoleSystem, RoleDeveloper:
		if !contentExists {
			return Message{}, newConversionError(
				ConversionCodeMissingRequired,
				"messages",
				"message content is required",
			)
		}
		content, contentErr := parseMessageContent(rawContent, false, false)
		if contentErr != nil {
			return Message{}, contentErr
		}
		return Message{Role: role, Content: content}, nil
	case RoleUser:
		if !contentExists {
			return Message{}, newConversionError(
				ConversionCodeMissingRequired,
				"messages",
				"message content is required",
			)
		}
		content, contentErr := parseMessageContent(rawContent, true, false)
		if contentErr != nil {
			return Message{}, contentErr
		}
		return Message{Role: role, Content: content}, nil
	case RoleAssistant:
		// assistant 可以使用 null 内容，但此时必须包含至少一个工具调用。
		var content []ContentPart
		if contentExists {
			content, err = parseMessageContent(rawContent, false, true)
			if err != nil {
				return Message{}, err
			}
		}
		var toolCalls []ToolCall
		if rawToolCalls, exists := fields["tool_calls"]; exists {
			toolCalls, err = parseToolCalls(rawToolCalls)
			if err != nil {
				return Message{}, err
			}
		}
		if len(content) == 0 && len(toolCalls) == 0 {
			return Message{}, newConversionError(
				ConversionCodeUnsupportedValue,
				"messages",
				"assistant message must contain content or tool calls",
			)
		}
		return Message{Role: role, Content: content, ToolCalls: toolCalls}, nil
	case RoleTool:
		if !contentExists {
			return Message{}, newConversionError(
				ConversionCodeMissingRequired,
				"messages",
				"tool message content is required",
			)
		}
		content, contentErr := parseMessageContent(rawContent, false, false)
		if contentErr != nil {
			return Message{}, contentErr
		}
		rawToolCallID, idExists := fields["tool_call_id"]
		if !idExists {
			return Message{}, newConversionError(
				ConversionCodeMissingRequired,
				"messages",
				"tool_call_id is required for tool messages",
			)
		}
		toolCallID, idErr := decodeIdentifier(
			rawToolCallID,
			"messages",
			"tool_call_id must be a non-empty string",
		)
		if idErr != nil {
			return Message{}, idErr
		}
		return Message{Role: role, Content: content, ToolCallID: toolCallID}, nil
	default:
		// role 已经在固定 switch 中验证，此分支只作为编译期完整性保护。
		return Message{}, newConversionError(
			ConversionCodeInvalidRequest,
			"messages",
			"message role could not be normalized",
		)
	}
}

// messageFieldAllowed 判断某个字段是否属于指定角色的固定兼容集合。
func messageFieldAllowed(role MessageRole, fieldName string) bool {
	// 1. role 和 content 是所有当前角色共有的字段。
	if fieldName == "role" || fieldName == "content" {
		return true
	}
	// 2. assistant 和 tool 分别拥有唯一的额外字段。
	switch role {
	case RoleAssistant:
		return fieldName == "tool_calls"
	case RoleTool:
		return fieldName == "tool_call_id"
	default:
		return false
	}
}

// parseMessageContent 规范化字符串、文本块和用户图片块。
func parseMessageContent(
	rawValue json.RawMessage,
	allowImages bool,
	allowNull bool,
) ([]ContentPart, error) {
	// 1. assistant 的 null 内容由调用方结合 tool_calls 决定是否合法。
	if isJSONNull(rawValue) {
		if allowNull {
			return nil, nil
		}
		return nil, newConversionError(
			ConversionCodeInvalidType,
			"messages",
			"message content must not be null",
		)
	}
	// 2. 字符串内容直接规范化为单个文本块。
	var textValue string
	if err := json.Unmarshal(rawValue, &textValue); err == nil {
		if textValue == "" {
			return nil, newConversionError(
				ConversionCodeUnsupportedValue,
				"messages",
				"message text content must not be empty",
			)
		}
		return []ContentPart{{Kind: ContentPartText, Text: textValue}}, nil
	}
	// 3. 非字符串内容必须是非空内容块数组。
	rawParts, err := decodeJSONArray(rawValue, "messages", false)
	if err != nil {
		return nil, err
	}
	// parts 与原数组等长预分配，转换后不会保留原始对象。
	parts := make([]ContentPart, 0, len(rawParts))
	for _, rawPart := range rawParts {
		part, parseErr := parseContentPart(rawPart, allowImages)
		if parseErr != nil {
			return nil, parseErr
		}
		parts = append(parts, part)
	}
	return parts, nil
}

// parseContentPart 解析一个 text 或 image_url 内容块。
func parseContentPart(rawValue json.RawMessage, allowImages bool) (ContentPart, error) {
	// 1. 内容块必须是对象且必须声明 type。
	fields, err := decodeJSONObject(rawValue, "messages", false)
	if err != nil {
		return ContentPart{}, err
	}
	rawType, typeExists := fields["type"]
	if !typeExists {
		return ContentPart{}, newConversionError(
			ConversionCodeMissingRequired,
			"messages",
			"content part type is required",
		)
	}
	partType, err := decodeNonEmptyString(
		rawType,
		"messages",
		"content part type must be a string",
	)
	if err != nil {
		return ContentPart{}, err
	}
	switch partType {
	case "text":
		// 2. 文本块只允许 type 和 text。
		if err := rejectUnknownNestedFields(fields, "messages", "type", "text"); err != nil {
			return ContentPart{}, err
		}
		rawText, textExists := fields["text"]
		if !textExists {
			return ContentPart{}, newConversionError(
				ConversionCodeMissingRequired,
				"messages",
				"text content is required",
			)
		}
		text, textErr := decodeNonEmptyString(
			rawText,
			"messages",
			"text content must be a non-empty string",
		)
		if textErr != nil {
			return ContentPart{}, textErr
		}
		return ContentPart{Kind: ContentPartText, Text: text}, nil
	case "image_url":
		// 3. 只有 user 消息允许携带图片。
		if !allowImages {
			return ContentPart{}, newConversionError(
				ConversionCodeUnsupportedValue,
				"messages",
				"image content is only supported in user messages",
			)
		}
		if err := rejectUnknownNestedFields(fields, "messages", "type", "image_url"); err != nil {
			return ContentPart{}, err
		}
		rawImageURL, imageExists := fields["image_url"]
		if !imageExists {
			return ContentPart{}, newConversionError(
				ConversionCodeMissingRequired,
				"messages",
				"image_url content is required",
			)
		}
		image, imageErr := parseImageURL(rawImageURL)
		if imageErr != nil {
			return ContentPart{}, imageErr
		}
		return ContentPart{Kind: ContentPartImage, Image: image}, nil
	default:
		return ContentPart{}, newConversionError(
			ConversionCodeUnsupportedValue,
			"messages",
			"content part type is not supported by the selected provider",
		)
	}
}

// parseImageURL 规范化 OpenAI image_url 对象中的 URL 或 data URL。
func parseImageURL(rawValue json.RawMessage) (ImageSource, error) {
	// 1. image_url 必须是只包含 url 和可选 detail 的对象。
	fields, err := decodeJSONObject(rawValue, "messages", false)
	if err != nil {
		return ImageSource{}, err
	}
	if err := rejectUnknownNestedFields(fields, "messages", "url", "detail"); err != nil {
		return ImageSource{}, err
	}
	rawURL, urlExists := fields["url"]
	if !urlExists {
		return ImageSource{}, newConversionError(
			ConversionCodeMissingRequired,
			"messages",
			"image URL is required",
		)
	}
	imageURL, err := decodeNonEmptyString(rawURL, "messages", "image URL must be a string")
	if err != nil {
		return ImageSource{}, err
	}
	if strings.TrimSpace(imageURL) != imageURL {
		return ImageSource{}, newConversionError(
			ConversionCodeUnsupportedValue,
			"messages",
			"image URL must not contain surrounding whitespace",
		)
	}
	// 2. detail 只有默认 auto 不改变语义；其他值没有 Anthropic 等价项。
	if rawDetail, exists := fields["detail"]; exists {
		detail, detailErr := decodeNonEmptyString(
			rawDetail,
			"messages",
			"image detail must be a string",
		)
		if detailErr != nil {
			return ImageSource{}, detailErr
		}
		if detail != "auto" {
			return ImageSource{}, newConversionError(
				ConversionCodeUnsupportedValue,
				"messages",
				"image detail is not supported by the selected provider",
			)
		}
	}
	// 3. data URL 和远程 URL 使用各自的严格解析路径。
	if strings.HasPrefix(strings.ToLower(imageURL), "data:") {
		return parseImageDataURL(imageURL)
	}
	parsedURL, parseErr := url.Parse(imageURL)
	normalizedScheme := ""
	if parsedURL != nil {
		normalizedScheme = strings.ToLower(parsedURL.Scheme)
	}
	if parseErr != nil ||
		parsedURL == nil ||
		(normalizedScheme != "http" && normalizedScheme != "https") ||
		parsedURL.Hostname() == "" ||
		parsedURL.User != nil {
		return ImageSource{}, newConversionError(
			ConversionCodeUnsupportedValue,
			"messages",
			"image URL must be an absolute HTTP or HTTPS URL",
		)
	}
	parsedURL.Scheme = normalizedScheme
	return ImageSource{Kind: ImageSourceURL, URL: parsedURL.String()}, nil
}

// parseImageDataURL 校验并规范化受支持图片的 base64 data URL。
func parseImageDataURL(value string) (ImageSource, error) {
	// 1. data URL 必须包含唯一的元数据与数据分隔逗号。
	commaIndex := strings.IndexByte(value, ',')
	if commaIndex < 0 || strings.IndexByte(value[commaIndex+1:], ',') >= 0 {
		return ImageSource{}, invalidImageDataError()
	}
	header := value[len("data:"):commaIndex]
	encodedData := value[commaIndex+1:]
	headerParts := strings.Split(header, ";")
	if len(headerParts) != 2 || !strings.EqualFold(headerParts[1], "base64") {
		return ImageSource{}, invalidImageDataError()
	}
	// 2. MIME 类型允许当前已支持供应商图片格式的并集。
	mediaType := strings.ToLower(headerParts[0])
	if !supportedImageMediaType(mediaType) {
		return ImageSource{}, invalidImageDataError()
	}
	// 3. 接受标准或无填充标准 base64，并统一重新编码为标准形式。
	decodedData, decodeErr := base64.StdEncoding.DecodeString(encodedData)
	if decodeErr != nil {
		decodedData, decodeErr = base64.RawStdEncoding.DecodeString(encodedData)
	}
	if decodeErr != nil || len(decodedData) == 0 {
		return ImageSource{}, invalidImageDataError()
	}
	return ImageSource{
		Kind:      ImageSourceBase64,
		MediaType: mediaType,
		Data:      base64.StdEncoding.EncodeToString(decodedData),
	}, nil
}

// invalidImageDataError 返回不包含 data URL 内容的固定图片错误。
func invalidImageDataError() *ConversionError {
	// 1. 固定参数和文本不会暴露内联图片内容。
	return newConversionError(
		ConversionCodeUnsupportedValue,
		"messages",
		"image data URL must contain a supported base64 image",
	)
}

// supportedImageMediaType 判断 MIME 类型是否可以无损转换给任一已支持供应商。
func supportedImageMediaType(mediaType string) bool {
	// 1. 白名单取 Anthropic 与 Gemini 当前公开图片格式的并集。
	switch mediaType {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/heic", "image/heif":
		return true
	default:
		return false
	}
}

// parseToolCalls 解析 assistant 消息中的函数调用。
func parseToolCalls(rawValue json.RawMessage) ([]ToolCall, error) {
	// 1. tool_calls 出现时必须是非空数组。
	rawCalls, err := decodeJSONArray(rawValue, "messages", false)
	if err != nil {
		return nil, err
	}
	// calls 保存规范化函数调用，seenIDs 保证单条消息内 ID 唯一。
	calls := make([]ToolCall, 0, len(rawCalls))
	seenIDs := make(map[string]struct{}, len(rawCalls))
	for _, rawCall := range rawCalls {
		// 2. 调用对象只允许 id、type、function 和 Google 兼容扩展。
		fields, parseErr := decodeJSONObject(rawCall, "messages", false)
		if parseErr != nil {
			return nil, parseErr
		}
		if parseErr = rejectUnknownNestedFields(
			fields,
			"messages",
			"id",
			"type",
			"function",
			"extra_content",
		); parseErr != nil {
			return nil, parseErr
		}
		rawID, idExists := fields["id"]
		rawType, typeExists := fields["type"]
		rawFunction, functionExists := fields["function"]
		if !idExists || !typeExists || !functionExists {
			return nil, newConversionError(
				ConversionCodeMissingRequired,
				"messages",
				"tool call id, type, and function are required",
			)
		}
		id, idErr := decodeIdentifier(rawID, "messages", "tool call id must be a non-empty string")
		if idErr != nil {
			return nil, idErr
		}
		if _, exists := seenIDs[id]; exists {
			return nil, newConversionError(
				ConversionCodeUnsupportedValue,
				"messages",
				"tool call identifiers must be unique",
			)
		}
		seenIDs[id] = struct{}{}
		callType, typeErr := decodeNonEmptyString(
			rawType,
			"messages",
			"tool call type must be a string",
		)
		if typeErr != nil {
			return nil, typeErr
		}
		if callType != "function" {
			return nil, newConversionError(
				ConversionCodeUnsupportedValue,
				"messages",
				"only function tool calls are supported",
			)
		}
		// 3. function 必须包含非空名称和可解析为对象的参数字符串。
		functionFields, functionErr := decodeJSONObject(rawFunction, "messages", false)
		if functionErr != nil {
			return nil, functionErr
		}
		if functionErr = rejectUnknownNestedFields(
			functionFields,
			"messages",
			"name",
			"arguments",
		); functionErr != nil {
			return nil, functionErr
		}
		rawName, nameExists := functionFields["name"]
		rawArguments, argumentsExist := functionFields["arguments"]
		if !nameExists || !argumentsExist {
			return nil, newConversionError(
				ConversionCodeMissingRequired,
				"messages",
				"tool call name and arguments are required",
			)
		}
		name, nameErr := decodeIdentifier(
			rawName,
			"messages",
			"tool call name must be a non-empty string",
		)
		if nameErr != nil {
			return nil, nameErr
		}
		var argumentsText string
		if unmarshalErr := json.Unmarshal(rawArguments, &argumentsText); unmarshalErr != nil {
			return nil, newConversionError(
				ConversionCodeInvalidType,
				"messages",
				"tool call arguments must be a JSON object string",
			)
		}
		arguments, argumentsErr := normalizeStrictJSONObject(
			[]byte(argumentsText),
			"messages",
			"tool call arguments must be a JSON object string",
		)
		if argumentsErr != nil {
			return nil, argumentsErr
		}
		// 4. 可选 Google 兼容扩展必须保持固定层级且只包含非空思考签名。
		thoughtSignature, signatureErr := parseThoughtSignature(fields["extra_content"])
		if signatureErr != nil {
			return nil, signatureErr
		}
		calls = append(calls, ToolCall{
			ID:               id,
			Name:             name,
			Arguments:        arguments,
			ThoughtSignature: thoughtSignature,
		})
	}
	return calls, nil
}

// parseThoughtSignature 严格解析工具调用中的 Google 思考签名兼容扩展。
func parseThoughtSignature(rawValue json.RawMessage) (string, error) {
	// 1. 字段省略时保留空值，表示历史中没有可回传的真实签名。
	if rawValue == nil {
		return "", nil
	}

	// 2. extra_content 只能包含 google 对象。
	extraFields, err := decodeJSONObject(rawValue, "messages", false)
	if err != nil {
		return "", err
	}
	if err := rejectUnknownNestedFields(extraFields, "messages", "google"); err != nil {
		return "", err
	}
	rawGoogle, googleExists := extraFields["google"]
	if !googleExists {
		return "", newConversionError(
			ConversionCodeMissingRequired,
			"messages",
			"extra_content.google is required",
		)
	}

	// 3. google 只能包含 thought_signature 字符串。
	googleFields, err := decodeJSONObject(rawGoogle, "messages", false)
	if err != nil {
		return "", err
	}
	if err := rejectUnknownNestedFields(
		googleFields,
		"messages",
		"thought_signature",
	); err != nil {
		return "", err
	}
	rawSignature, signatureExists := googleFields["thought_signature"]
	if !signatureExists {
		return "", newConversionError(
			ConversionCodeMissingRequired,
			"messages",
			"thought_signature is required",
		)
	}

	// 4. 签名保持原值，拒绝空值和超过协议资源上限的输入。
	var signature string
	if err := json.Unmarshal(rawSignature, &signature); err != nil {
		return "", newConversionError(
			ConversionCodeInvalidType,
			"messages",
			"thought_signature must be a string",
		)
	}
	if signature == "" || len(signature) > maxThoughtSignatureBytes {
		return "", newConversionError(
			ConversionCodeUnsupportedValue,
			"messages",
			"thought_signature must be a non-empty string within the size limit",
		)
	}
	return signature, nil
}

// parseStreamingOptions 解析 stream 与本地 include_usage 输出控制。
func parseStreamingOptions(
	fields map[string]json.RawMessage,
) (bool, bool, error) {
	// 1. stream 可省略，出现时必须是严格布尔值。
	streaming := false
	if rawStream, exists := fields["stream"]; exists {
		var streamValue *bool
		if err := json.Unmarshal(rawStream, &streamValue); err != nil || streamValue == nil {
			return false, false, newConversionError(
				ConversionCodeInvalidType,
				"stream",
				"stream must be a boolean",
			)
		}
		streaming = *streamValue
	}
	// 2. stream_options 只能伴随启用的流式请求。
	rawOptions, optionsExist := fields["stream_options"]
	if !optionsExist {
		return streaming, false, nil
	}
	if !streaming {
		return false, false, newConversionError(
			ConversionCodeUnsupportedValue,
			"stream_options",
			"stream_options requires stream to be true",
		)
	}
	options, err := decodeJSONObject(rawOptions, "stream_options", false)
	if err != nil {
		return false, false, err
	}
	if err := rejectUnknownNestedFields(options, "stream_options", "include_usage"); err != nil {
		return false, false, err
	}
	// 3. include_usage 可省略，出现时必须是严格布尔值。
	includeUsage := false
	if rawIncludeUsage, exists := options["include_usage"]; exists {
		var includeValue *bool
		if err := json.Unmarshal(rawIncludeUsage, &includeValue); err != nil || includeValue == nil {
			return false, false, newConversionError(
				ConversionCodeInvalidType,
				"stream_options",
				"include_usage must be a boolean",
			)
		}
		includeUsage = *includeValue
	}
	return streaming, includeUsage, nil
}

// parseOptionalUnitInterval 解析可选的零到一浮点参数。
func parseOptionalUnitInterval(
	fields map[string]json.RawMessage,
	paramName string,
) (*float64, error) {
	// 1. 字段省略时保留 nil，以便上游使用自身默认值。
	rawValue, exists := fields[paramName]
	if !exists {
		return nil, nil
	}
	// 2. 出现时必须是有限 JSON 数值且位于闭区间零到一。
	var value float64
	if err := json.Unmarshal(rawValue, &value); err != nil {
		return nil, newConversionError(
			ConversionCodeInvalidType,
			paramName,
			"sampling value must be a number between zero and one",
		)
	}
	if value < 0 || value > 1 {
		return nil, newConversionError(
			ConversionCodeUnsupportedValue,
			paramName,
			"sampling value must be a number between zero and one",
		)
	}
	return &value, nil
}

// parseStopSequences 规范化字符串或非空字符串数组。
func parseStopSequences(fields map[string]json.RawMessage) ([]string, error) {
	// 1. 字段省略时不向供应商发送停止序列。
	rawValue, exists := fields["stop"]
	if !exists {
		return nil, nil
	}
	// 2. 单个非空字符串规范化为单元素数组。
	var singleValue string
	if err := json.Unmarshal(rawValue, &singleValue); err == nil {
		if singleValue == "" {
			return nil, invalidStopSequenceError()
		}
		return []string{singleValue}, nil
	}
	// 3. 数组必须非空且每个元素都是非空字符串。
	rawItems, err := decodeJSONArray(rawValue, "stop", false)
	if err != nil {
		return nil, err
	}
	sequences := make([]string, 0, len(rawItems))
	for _, rawItem := range rawItems {
		var sequence string
		if unmarshalErr := json.Unmarshal(rawItem, &sequence); unmarshalErr != nil || sequence == "" {
			return nil, invalidStopSequenceError()
		}
		sequences = append(sequences, sequence)
	}
	return sequences, nil
}

// invalidStopSequenceError 返回固定的停止序列字段错误。
func invalidStopSequenceError() *ConversionError {
	// 1. 错误文本不会包含调用方停止内容。
	return newConversionError(
		ConversionCodeUnsupportedValue,
		"stop",
		"stop must be a non-empty string or an array of non-empty strings",
	)
}

// validateSingleChoice 限制 Anthropic 单响应语义只能接收 n 等于一。
func validateSingleChoice(fields map[string]json.RawMessage) error {
	// 1. 省略 n 时 OpenAI 默认生成单个结果。
	rawValue, exists := fields["n"]
	if !exists {
		return nil
	}
	// 2. 出现时必须是整数一。
	var value int64
	if err := json.Unmarshal(rawValue, &value); err != nil {
		return newConversionError(
			ConversionCodeInvalidType,
			"n",
			"n must be one",
		)
	}
	if value != 1 {
		return newConversionError(
			ConversionCodeUnsupportedValue,
			"n",
			"n must be one",
		)
	}
	return nil
}

// parseTools 解析并验证名称唯一的函数工具集合。
func parseTools(fields map[string]json.RawMessage) ([]Tool, error) {
	// 1. 省略 tools 时返回空集合。
	rawValue, exists := fields["tools"]
	if !exists {
		return nil, nil
	}
	rawTools, err := decodeJSONArray(rawValue, "tools", true)
	if err != nil {
		return nil, err
	}
	// tools 保存规范化定义，seenNames 保证后续指定工具没有歧义。
	tools := make([]Tool, 0, len(rawTools))
	seenNames := make(map[string]struct{}, len(rawTools))
	for _, rawTool := range rawTools {
		// 2. 工具对象只能包含 type 和 function。
		toolFields, parseErr := decodeJSONObject(rawTool, "tools", false)
		if parseErr != nil {
			return nil, parseErr
		}
		if parseErr = rejectUnknownNestedFields(toolFields, "tools", "type", "function"); parseErr != nil {
			return nil, parseErr
		}
		rawType, typeExists := toolFields["type"]
		rawFunction, functionExists := toolFields["function"]
		if !typeExists || !functionExists {
			return nil, newConversionError(
				ConversionCodeMissingRequired,
				"tools",
				"tool type and function are required",
			)
		}
		toolType, typeErr := decodeNonEmptyString(
			rawType,
			"tools",
			"tool type must be a string",
		)
		if typeErr != nil {
			return nil, typeErr
		}
		if toolType != "function" {
			return nil, newConversionError(
				ConversionCodeUnsupportedValue,
				"tools",
				"only function tools are supported",
			)
		}
		// 3. function 定义必须包含名称和对象形式的 parameters。
		functionFields, functionErr := decodeJSONObject(rawFunction, "tools", false)
		if functionErr != nil {
			return nil, functionErr
		}
		if functionErr = rejectUnknownNestedFields(
			functionFields,
			"tools",
			"name",
			"description",
			"parameters",
			"strict",
		); functionErr != nil {
			return nil, functionErr
		}
		if rawStrict, strictExists := functionFields["strict"]; strictExists && !isJSONNull(rawStrict) {
			return nil, newConversionError(
				ConversionCodeUnsupportedValue,
				"tools",
				"strict function tools are not supported by the selected provider",
			)
		}
		rawName, nameExists := functionFields["name"]
		rawParameters, parametersExist := functionFields["parameters"]
		if !nameExists || !parametersExist {
			return nil, newConversionError(
				ConversionCodeMissingRequired,
				"tools",
				"tool name and parameters are required",
			)
		}
		name, nameErr := decodeIdentifier(
			rawName,
			"tools",
			"tool name must be a non-empty string",
		)
		if nameErr != nil {
			return nil, nameErr
		}
		if _, duplicate := seenNames[name]; duplicate {
			return nil, newConversionError(
				ConversionCodeUnsupportedValue,
				"tools",
				"tool names must be unique",
			)
		}
		seenNames[name] = struct{}{}
		parameters, parametersErr := normalizeStrictJSONObject(
			rawParameters,
			"tools",
			"tool parameters must be a JSON object",
		)
		if parametersErr != nil {
			return nil, parametersErr
		}
		// 4. description 省略时保持空字符串，出现时必须是字符串。
		description := ""
		if rawDescription, descriptionExists := functionFields["description"]; descriptionExists {
			if unmarshalErr := json.Unmarshal(rawDescription, &description); unmarshalErr != nil {
				return nil, newConversionError(
					ConversionCodeInvalidType,
					"tools",
					"tool description must be a string",
				)
			}
		}
		tools = append(tools, Tool{
			Name:        name,
			Description: description,
			InputSchema: parameters,
		})
	}
	return tools, nil
}

// parseToolChoice 解析字符串或指定函数对象形式的工具选择。
func parseToolChoice(
	fields map[string]json.RawMessage,
	tools []Tool,
) (ToolChoice, error) {
	// 1. 省略时应用 OpenAI 的默认语义。
	rawValue, exists := fields["tool_choice"]
	if !exists {
		if len(tools) == 0 {
			return ToolChoice{Kind: ToolChoiceNone}, nil
		}
		return ToolChoice{Kind: ToolChoiceAuto}, nil
	}
	// 2. 字符串形式支持 auto、required 和 none。
	var stringChoice string
	if err := json.Unmarshal(rawValue, &stringChoice); err == nil {
		switch stringChoice {
		case "auto":
			if len(tools) == 0 {
				return ToolChoice{}, invalidToolChoiceError()
			}
			return ToolChoice{Kind: ToolChoiceAuto}, nil
		case "required":
			if len(tools) == 0 {
				return ToolChoice{}, invalidToolChoiceError()
			}
			return ToolChoice{Kind: ToolChoiceRequired}, nil
		case "none":
			return ToolChoice{Kind: ToolChoiceNone}, nil
		default:
			return ToolChoice{}, invalidToolChoiceError()
		}
	}
	// 3. 对象形式必须指定已声明的函数名称。
	choiceFields, err := decodeJSONObject(rawValue, "tool_choice", false)
	if err != nil {
		return ToolChoice{}, err
	}
	if err := rejectUnknownNestedFields(choiceFields, "tool_choice", "type", "function"); err != nil {
		return ToolChoice{}, err
	}
	rawType, typeExists := choiceFields["type"]
	rawFunction, functionExists := choiceFields["function"]
	if !typeExists || !functionExists {
		return ToolChoice{}, invalidToolChoiceError()
	}
	choiceType, typeErr := decodeNonEmptyString(
		rawType,
		"tool_choice",
		"tool_choice type must be a string",
	)
	if typeErr != nil {
		return ToolChoice{}, typeErr
	}
	if choiceType != "function" {
		return ToolChoice{}, invalidToolChoiceError()
	}
	functionFields, functionErr := decodeJSONObject(rawFunction, "tool_choice", false)
	if functionErr != nil {
		return ToolChoice{}, functionErr
	}
	if functionErr = rejectUnknownNestedFields(functionFields, "tool_choice", "name"); functionErr != nil {
		return ToolChoice{}, functionErr
	}
	rawName, nameExists := functionFields["name"]
	if !nameExists {
		return ToolChoice{}, invalidToolChoiceError()
	}
	name, nameErr := decodeIdentifier(
		rawName,
		"tool_choice",
		"tool_choice function name must be a non-empty string",
	)
	if nameErr != nil {
		return ToolChoice{}, nameErr
	}
	if !toolNameExists(tools, name) {
		return ToolChoice{}, invalidToolChoiceError()
	}
	return ToolChoice{Kind: ToolChoiceNamed, Name: name}, nil
}

// invalidToolChoiceError 返回不反射工具名的固定工具选择错误。
func invalidToolChoiceError() *ConversionError {
	// 1. 工具名称可能来自调用方，因此固定错误中不包含名称。
	return newConversionError(
		ConversionCodeUnsupportedValue,
		"tool_choice",
		"tool_choice must reference an available function tool",
	)
}

// toolNameExists 判断规范化工具集合是否包含指定名称。
func toolNameExists(tools []Tool, name string) bool {
	// 1. 工具数量受请求正文上限约束，线性查找保持实现简单且稳定。
	for _, tool := range tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

// parseParallelToolCalls 解析并验证并行工具调用开关的适用范围。
func parseParallelToolCalls(
	fields map[string]json.RawMessage,
	tools []Tool,
	toolChoice ToolChoice,
) (*bool, error) {
	// 1. 字段省略时保留 nil，由目标供应商使用默认行为。
	rawValue, exists := fields["parallel_tool_calls"]
	if !exists {
		return nil, nil
	}
	var value *bool
	if err := json.Unmarshal(rawValue, &value); err != nil || value == nil {
		return nil, newConversionError(
			ConversionCodeInvalidType,
			"parallel_tool_calls",
			"parallel_tool_calls must be a boolean",
		)
	}
	// 2. 没有实际可用工具时该字段无法保留任何语义。
	if len(tools) == 0 || toolChoice.Kind == ToolChoiceNone {
		return nil, newConversionError(
			ConversionCodeUnsupportedValue,
			"parallel_tool_calls",
			"parallel_tool_calls requires enabled tools",
		)
	}
	return value, nil
}

// decodeJSONObject 解码单个对象并拒绝直接重复字段和尾随 JSON。
func decodeJSONObject(
	rawValue []byte,
	paramName string,
	topLevel bool,
) (map[string]json.RawMessage, error) {
	// 1. 首个令牌必须是对象起始符。
	decoder := json.NewDecoder(bytes.NewReader(rawValue))
	firstToken, err := decoder.Token()
	if err != nil {
		return nil, invalidJSONObjectError(paramName, topLevel)
	}
	delimiter, isDelimiter := firstToken.(json.Delim)
	if !isDelimiter || delimiter != '{' {
		return nil, invalidJSONObjectError(paramName, topLevel)
	}
	// fields 保存每个字段的独立 RawMessage，便于后续按字段严格解析。
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		// 2. JSON object 的字段名必须是字符串且不能重复。
		keyToken, keyErr := decoder.Token()
		if keyErr != nil {
			return nil, invalidJSONObjectError(paramName, topLevel)
		}
		fieldName, isString := keyToken.(string)
		if !isString {
			return nil, invalidJSONObjectError(paramName, topLevel)
		}
		if _, duplicate := fields[fieldName]; duplicate {
			return nil, newConversionError(
				ConversionCodeInvalidRequest,
				paramName,
				"JSON object contains a duplicate field",
			)
		}
		var fieldValue json.RawMessage
		if decodeErr := decoder.Decode(&fieldValue); decodeErr != nil {
			return nil, invalidJSONObjectError(paramName, topLevel)
		}
		fields[fieldName] = fieldValue
	}
	// 3. 消费对象结束符并要求剩余内容只有空白。
	closingToken, closingErr := decoder.Token()
	if closingErr != nil {
		return nil, invalidJSONObjectError(paramName, topLevel)
	}
	closingDelimiter, isClosingDelimiter := closingToken.(json.Delim)
	if !isClosingDelimiter || closingDelimiter != '}' {
		return nil, invalidJSONObjectError(paramName, topLevel)
	}
	if trailingErr := decoder.Decode(&struct{}{}); !errors.Is(trailingErr, io.EOF) {
		return nil, invalidJSONObjectError(paramName, topLevel)
	}
	return fields, nil
}

// invalidJSONObjectError 根据层级返回固定对象格式错误。
func invalidJSONObjectError(paramName string, topLevel bool) *ConversionError {
	// 1. 顶层语法错误属于整个请求，嵌套错误属于已知字段类型。
	if topLevel {
		return newConversionError(
			ConversionCodeInvalidRequest,
			"",
			"request body must be a single JSON object",
		)
	}
	return newConversionError(
		ConversionCodeInvalidType,
		paramName,
		"field must be a JSON object",
	)
}

// decodeJSONArray 解码单个数组并按调用方要求处理空数组。
func decodeJSONArray(
	rawValue []byte,
	paramName string,
	allowEmpty bool,
) ([]json.RawMessage, error) {
	// 1. 首个令牌必须是数组起始符。
	decoder := json.NewDecoder(bytes.NewReader(rawValue))
	firstToken, err := decoder.Token()
	if err != nil {
		return nil, invalidJSONArrayError(paramName)
	}
	delimiter, isDelimiter := firstToken.(json.Delim)
	if !isDelimiter || delimiter != '[' {
		return nil, invalidJSONArrayError(paramName)
	}
	// items 保存数组元素的独立原始 JSON。
	items := make([]json.RawMessage, 0)
	for decoder.More() {
		var item json.RawMessage
		if decodeErr := decoder.Decode(&item); decodeErr != nil {
			return nil, invalidJSONArrayError(paramName)
		}
		items = append(items, item)
	}
	// 2. 消费结束符并拒绝任何尾随 JSON。
	closingToken, closingErr := decoder.Token()
	if closingErr != nil {
		return nil, invalidJSONArrayError(paramName)
	}
	closingDelimiter, isClosingDelimiter := closingToken.(json.Delim)
	if !isClosingDelimiter || closingDelimiter != ']' {
		return nil, invalidJSONArrayError(paramName)
	}
	if trailingErr := decoder.Decode(&struct{}{}); !errors.Is(trailingErr, io.EOF) {
		return nil, invalidJSONArrayError(paramName)
	}
	if len(items) == 0 && !allowEmpty {
		return nil, newConversionError(
			ConversionCodeUnsupportedValue,
			paramName,
			"array must contain at least one item",
		)
	}
	return items, nil
}

// invalidJSONArrayError 返回固定的已知字段数组类型错误。
func invalidJSONArrayError(paramName string) *ConversionError {
	// 1. 参数名由包内协议分支提供，不使用请求控制的字段名。
	return newConversionError(
		ConversionCodeInvalidType,
		paramName,
		"field must be a JSON array",
	)
}

// normalizeStrictJSONObject 验证对象结构、所有层级重复键并复制规范化原文。
func normalizeStrictJSONObject(
	rawValue []byte,
	paramName string,
	message string,
) (json.RawMessage, error) {
	// 1. 顶层必须是单个对象。
	if _, err := decodeJSONObject(rawValue, paramName, false); err != nil {
		var conversionErr *ConversionError
		if errors.As(err, &conversionErr) &&
			conversionErr.Code == ConversionCodeInvalidRequest {
			return nil, conversionErr
		}
		return nil, newConversionError(
			ConversionCodeInvalidType,
			paramName,
			message,
		)
	}
	// 2. 任意嵌套对象中的重复字段都会改变工具语义，因此必须拒绝。
	if err := validateJSONNoDuplicateFields(rawValue); err != nil {
		code := ConversionCodeInvalidRequest
		if errors.Is(err, errJSONDepthExceeded) {
			code = ConversionCodeUnsupportedValue
		}
		return nil, newConversionError(code, paramName, message)
	}
	// 3. 复制去除外围空白后的 JSON，避免返回结构持有调用方 body。
	trimmedValue := bytes.TrimSpace(rawValue)
	normalizedValue := make(json.RawMessage, len(trimmedValue))
	copy(normalizedValue, trimmedValue)
	return normalizedValue, nil
}

// validateJSONNoDuplicateFields 遍历完整 JSON 并拒绝任意对象层级的重复字段。
func validateJSONNoDuplicateFields(rawValue []byte) error {
	// 1. UseNumber 避免检查阶段把大整数转换为 float64。
	decoder := json.NewDecoder(bytes.NewReader(rawValue))
	decoder.UseNumber()
	firstToken, err := decoder.Token()
	if err != nil {
		return err
	}
	if err := walkJSONValue(decoder, firstToken, 0); err != nil {
		return err
	}
	// 2. 完整值后必须直接到达 EOF。
	if trailingToken, trailingErr := decoder.Token(); trailingErr == nil || trailingToken != nil {
		return errors.New("unexpected trailing JSON")
	} else if !errors.Is(trailingErr, io.EOF) {
		return trailingErr
	}
	return nil
}

// walkJSONValue 递归消费一个 JSON 值并检查对象键唯一性。
func walkJSONValue(decoder *json.Decoder, token any, depth int) error {
	// 1. 限制容器嵌套深度，原始值不会出现在错误中。
	if depth > maxJSONDepth {
		return errJSONDepthExceeded
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return nil
	}
	switch delimiter {
	case '{':
		// seenFields 只保存当前对象层级的字段名。
		seenFields := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			fieldName, isString := keyToken.(string)
			if !isString {
				return errors.New("JSON object key is not a string")
			}
			if _, duplicate := seenFields[fieldName]; duplicate {
				return errDuplicateJSONObjectField
			}
			seenFields[fieldName] = struct{}{}
			valueToken, valueErr := decoder.Token()
			if valueErr != nil {
				return valueErr
			}
			if valueErr = walkJSONValue(decoder, valueToken, depth+1); valueErr != nil {
				return valueErr
			}
		}
		closingToken, closingErr := decoder.Token()
		if closingErr != nil || closingToken != json.Delim('}') {
			return errors.New("JSON object is not closed")
		}
	case '[':
		for decoder.More() {
			valueToken, err := decoder.Token()
			if err != nil {
				return err
			}
			if err = walkJSONValue(decoder, valueToken, depth+1); err != nil {
				return err
			}
		}
		closingToken, closingErr := decoder.Token()
		if closingErr != nil || closingToken != json.Delim(']') {
			return errors.New("JSON array is not closed")
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	return nil
}

// decodeNonEmptyString 解码已知字段的非空字符串值。
func decodeNonEmptyString(
	rawValue json.RawMessage,
	paramName string,
	message string,
) (string, error) {
	// 1. null、数值、数组和对象都不能解码为字符串。
	var value string
	if err := json.Unmarshal(rawValue, &value); err != nil {
		return "", newConversionError(ConversionCodeInvalidType, paramName, message)
	}
	// 2. 普通文本允许空白，但必须至少包含一个字节。
	if value == "" {
		return "", newConversionError(ConversionCodeUnsupportedValue, paramName, message)
	}
	return value, nil
}

// decodeIdentifier 解码不允许首尾空白的非空标识符。
func decodeIdentifier(
	rawValue json.RawMessage,
	paramName string,
	message string,
) (string, error) {
	// 1. 先应用普通非空字符串类型约束。
	value, err := decodeNonEmptyString(rawValue, paramName, message)
	if err != nil {
		return "", err
	}
	// 2. 标识符不能通过静默裁剪改变工具关联语义。
	if strings.TrimSpace(value) != value {
		return "", newConversionError(
			ConversionCodeUnsupportedValue,
			paramName,
			message,
		)
	}
	return value, nil
}

// rejectUnknownNestedFields 拒绝固定嵌套对象中的额外字段。
func rejectUnknownNestedFields(
	fields map[string]json.RawMessage,
	paramName string,
	allowedNames ...string,
) error {
	// 1. allowed 保存由调用点提供的固定字段集合。
	allowed := make(map[string]struct{}, len(allowedNames))
	for _, allowedName := range allowedNames {
		allowed[allowedName] = struct{}{}
	}
	// 2. 稳定排序后检查，错误不反射未知字段名。
	for _, fieldName := range sortedJSONFieldNames(fields) {
		if _, exists := allowed[fieldName]; !exists {
			return newConversionError(
				ConversionCodeUnknownField,
				paramName,
				"field contains an unsupported nested property",
			)
		}
	}
	return nil
}

// sortedJSONFieldNames 返回稳定排序的对象字段名。
func sortedJSONFieldNames(fields map[string]json.RawMessage) []string {
	// 1. names 预分配对象字段数量并复制所有键。
	names := make([]string, 0, len(fields))
	for fieldName := range fields {
		names = append(names, fieldName)
	}
	// 2. 字典序保证跨进程和跨 Go 版本结果稳定。
	sort.Strings(names)
	return names
}

// isJSONNull 判断原始值是否为大小写固定的 JSON null。
func isJSONNull(rawValue json.RawMessage) bool {
	// 1. JSON 语法已由外层解码器验证，只需去除允许的外围空白。
	return bytes.Equal(bytes.TrimSpace(rawValue), []byte("null"))
}
