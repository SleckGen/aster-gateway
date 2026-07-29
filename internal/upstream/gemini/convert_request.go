package gemini

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"

	"aster-gateway/internal/modelapi"
)

// Gemini 请求转换资源上限与兼容常量。
const (
	// maxInlineImageBytes 是单个请求全部解码后内联图片的累计上限。
	maxInlineImageBytes = 16 << 20
	// maxFunctionNameBytes 是 Gemini 函数名称的最大字节数。
	maxFunctionNameBytes = 128
	// maxStopSequences 是 Gemini 单次请求允许发送的停止序列数量。
	maxStopSequences = 5
	// thoughtSignatureCompatibility 是 Google 为缺失历史签名提供的兼容常量。
	thoughtSignatureCompatibility = "skip_thought_signature_validator"
)

// ConvertChatRequest 把规范化聊天请求转换为 Gemini GenerateContent 原生请求。
func ConvertChatRequest(request modelapi.ChatRequest) (GenerateContentRequest, error) {
	// 1. 防御手工构造的模型、令牌上限和核心消息集合。
	model := strings.TrimSpace(request.Model)
	if !validModelName(model) || model != request.Model {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"model",
			"model identifier is not supported by the selected provider",
		)
	}
	if request.MaxTokens <= 0 || request.MaxTokens > math.MaxInt32 {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"max_completion_tokens",
			"token limit must be a supported positive integer",
		)
	}
	if len(request.Messages) == 0 {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeMissingRequired,
			"messages",
			"messages is required",
		)
	}
	if request.IncludeUsage && !request.Stream {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"stream_options",
			"include_usage requires stream true",
		)
	}
	if request.Temperature != nil {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"temperature",
			"temperature is not supported by the selected provider",
		)
	}
	if request.TopP != nil {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"top_p",
			"top_p is not supported by the selected provider",
		)
	}
	if request.ParallelToolCalls != nil && !*request.ParallelToolCalls {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"parallel_tool_calls",
			"parallel_tool_calls false is not supported by the selected provider",
		)
	}

	// 2. 提升对话开头的系统类纯文本消息。
	systemParts := make([]Part, 0)
	messageIndex := 0
	for messageIndex < len(request.Messages) {
		message := request.Messages[messageIndex]
		if message.Role != modelapi.RoleSystem &&
			message.Role != modelapi.RoleDeveloper {
			break
		}
		if len(message.Content) == 0 ||
			len(message.ToolCalls) != 0 ||
			message.ToolCallID != "" {
			return GenerateContentRequest{}, invalidMessageShapeError()
		}
		parts, err := convertTextParts(message.Content)
		if err != nil {
			return GenerateContentRequest{}, err
		}
		systemParts = append(systemParts, parts...)
		messageIndex++
	}

	// 3. 按目标角色转换普通轮次，并完整消费紧邻工具结果。
	contents := make([]Content, 0, len(request.Messages)-messageIndex)
	knownToolCallIDs := make(map[string]struct{})
	inlineImageBytes := 0
	for ; messageIndex < len(request.Messages); messageIndex++ {
		message := request.Messages[messageIndex]
		if err := validateMessageShape(message); err != nil {
			return GenerateContentRequest{}, err
		}
		switch message.Role {
		case modelapi.RoleSystem, modelapi.RoleDeveloper:
			return GenerateContentRequest{}, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"system and developer messages must appear before the conversation",
			)
		case modelapi.RoleUser:
			parts, decodedBytes, err := convertUserParts(
				message.Content,
				maxInlineImageBytes-inlineImageBytes,
			)
			if err != nil {
				return GenerateContentRequest{}, err
			}
			if decodedBytes > maxInlineImageBytes-inlineImageBytes {
				return GenerateContentRequest{}, invalidImageSourceError()
			}
			inlineImageBytes += decodedBytes
			contents = appendMergedContent(contents, "user", parts)
		case modelapi.RoleAssistant:
			parts, err := convertTextParts(message.Content)
			if err != nil && len(message.Content) != 0 {
				return GenerateContentRequest{}, err
			}
			// assistantToolNames 保存本轮 ID 到函数名的映射。
			assistantToolNames := make(map[string]string, len(message.ToolCalls))
			callParts, err := convertHistoricalFunctionCalls(
				message.ToolCalls,
				knownToolCallIDs,
				assistantToolNames,
			)
			if err != nil {
				return GenerateContentRequest{}, err
			}
			parts = append(parts, callParts...)
			if len(parts) == 0 {
				return GenerateContentRequest{}, requestConversionError(
					modelapi.ConversionCodeUnsupportedValue,
					"messages",
					"assistant message must contain content or tool calls",
				)
			}
			contents = appendMergedContent(contents, "model", parts)

			// 4. 带函数调用的 model 轮次必须紧邻完整的连续工具结果。
			if len(assistantToolNames) > 0 {
				resultContent, nextIndex, resultErr := convertToolResultTurn(
					request.Messages,
					messageIndex+1,
					assistantToolNames,
					&inlineImageBytes,
				)
				if resultErr != nil {
					return GenerateContentRequest{}, resultErr
				}
				contents = appendMergedContent(
					contents,
					resultContent.Role,
					resultContent.Parts,
				)
				messageIndex = nextIndex - 1
			}
		case modelapi.RoleTool:
			return GenerateContentRequest{}, requestToolResultOrderError()
		default:
			return GenerateContentRequest{}, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"message role is not supported by the selected provider",
			)
		}
	}

	// 5. Gemini 不接受 assistant 预填充，普通末轮还必须含非空文本。
	if len(contents) == 0 || contents[len(contents)-1].Role != "user" {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"final conversation turn must be a user message",
		)
	}
	if !validFinalUserTurn(contents[len(contents)-1]) {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"final user turn must contain non-empty text or function responses",
		)
	}

	// 6. 转换函数声明、选择策略和停止序列。
	tools, toolConfig, err := convertTools(
		request.Tools,
		request.ToolChoice,
		request.ParallelToolCalls,
	)
	if err != nil {
		return GenerateContentRequest{}, err
	}
	if len(request.StopSequences) > maxStopSequences {
		return GenerateContentRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"stop",
			"stop must contain at most five sequences",
		)
	}
	stopSequences := make([]string, 0, len(request.StopSequences))
	for _, sequence := range request.StopSequences {
		if sequence == "" {
			return GenerateContentRequest{}, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"stop",
				"stop sequence must not be empty",
			)
		}
		stopSequences = append(stopSequences, sequence)
	}

	// 7. IncludeUsage 与 Stream 只作为客户端选择和下游输出元信息。
	converted := GenerateContentRequest{
		Model:        model,
		Stream:       request.Stream,
		IncludeUsage: request.IncludeUsage,
		Contents:     contents,
		GenerationConfig: &GenerationConfig{
			MaxOutputTokens: int(request.MaxTokens),
			StopSequences:   stopSequences,
		},
		Tools:      tools,
		ToolConfig: toolConfig,
	}
	if len(systemParts) > 0 {
		converted.SystemInstruction = &Content{Parts: systemParts}
	}
	return converted, nil
}

// validModelName 判断模型标识是否满足 URL 路径白名单。
func validModelName(model string) bool {
	// 1. 长度、models 前缀和首字符必须满足固定约束。
	if len(model) == 0 || len(model) > 128 ||
		strings.HasPrefix(strings.ToLower(model), "models/") ||
		!isASCIIAlphaNumeric(model[0]) {
		return false
	}

	// 2. 后续字符只允许不会改变路径结构的安全集合。
	for index := 1; index < len(model); index++ {
		current := model[index]
		if !isASCIIAlphaNumeric(current) &&
			current != '.' &&
			current != '_' &&
			current != '-' {
			return false
		}
	}
	return true
}

// isASCIIAlphaNumeric 判断一个字节是否为 ASCII 字母或数字。
func isASCIIAlphaNumeric(value byte) bool {
	// 1. 显式范围检查不会把 Unicode 字符误当作路径安全字符。
	return (value >= 'a' && value <= 'z') ||
		(value >= 'A' && value <= 'Z') ||
		(value >= '0' && value <= '9')
}

// convertTextParts 把只允许文本的规范化内容转换为 Gemini Part。
func convertTextParts(parts []modelapi.ContentPart) ([]Part, error) {
	// 1. 空内容由调用方结合 assistant 函数调用决定是否合法。
	converted := make([]Part, 0, len(parts))
	for _, part := range parts {
		if part.Kind != modelapi.ContentPartText || part.Text == "" {
			return nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"message content cannot be converted to text",
			)
		}
		text := part.Text
		converted = append(converted, Part{Text: &text})
	}
	return converted, nil
}

// convertUserParts 把用户文本与内联图片转换为 Gemini Part。
func convertUserParts(
	parts []modelapi.ContentPart,
	remainingImageBytes int,
) ([]Part, int, error) {
	// 1. 用户消息必须至少包含一个规范化内容块。
	if len(parts) == 0 || remainingImageBytes < 0 {
		return nil, 0, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"user message content must not be empty",
		)
	}
	converted := make([]Part, 0, len(parts))
	decodedBytes := 0
	for _, part := range parts {
		switch part.Kind {
		case modelapi.ContentPartText:
			if part.Text == "" {
				return nil, 0, requestConversionError(
					modelapi.ConversionCodeUnsupportedValue,
					"messages",
					"message text content must not be empty",
				)
			}
			text := part.Text
			converted = append(converted, Part{Text: &text})
		case modelapi.ContentPartImage:
			// 2. Gemini 只接受本地已经规范化的受支持 base64 图片。
			inlineData, size, err := convertInlineImage(
				part.Image,
				remainingImageBytes-decodedBytes,
			)
			if err != nil {
				return nil, 0, err
			}
			if size > maxInlineImageBytes-decodedBytes {
				return nil, 0, invalidImageSourceError()
			}
			decodedBytes += size
			converted = append(converted, Part{InlineData: &inlineData})
		default:
			return nil, 0, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"message content type is not supported by the selected provider",
			)
		}
	}
	return converted, decodedBytes, nil
}

// convertInlineImage 校验并转换一张 Gemini 内联图片。
func convertInlineImage(
	source modelapi.ImageSource,
	remainingBytes int,
) (InlineData, int, error) {
	// 1. 远程 URL 和未知来源都不能由网关下载或伪装为文件 URI。
	if source.Kind != modelapi.ImageSourceBase64 ||
		!supportedGeminiImageMediaType(source.MediaType) ||
		source.Data == "" {
		return InlineData{}, 0, invalidImageSourceError()
	}

	// 2. 解码前精确计算标准 base64 字节数，避免 padding 造成误拒绝或超限分配。
	decodedSize, validSize := exactBase64DecodedSize(source.Data)
	if !validSize || remainingBytes < 0 || decodedSize > remainingBytes {
		return InlineData{}, 0, invalidImageSourceError()
	}

	// 3. 只接受规范化标准 base64，并限制解码后有效负载。
	decoded, err := base64.StdEncoding.DecodeString(source.Data)
	if err != nil || len(decoded) == 0 || len(decoded) != decodedSize ||
		base64.StdEncoding.EncodeToString(decoded) != source.Data {
		return InlineData{}, 0, invalidImageSourceError()
	}
	return InlineData{MIMEType: source.MediaType, Data: source.Data}, len(decoded), nil
}

// exactBase64DecodedSize 计算规范标准 base64 的精确解码字节数。
func exactBase64DecodedSize(data string) (int, bool) {
	// 1. 标准编码长度必须为四的倍数，尾部最多包含两个 padding。
	if data == "" || len(data)%4 != 0 {
		return 0, false
	}
	padding := 0
	if data[len(data)-1] == '=' {
		padding = 1
		if len(data) >= 2 && data[len(data)-2] == '=' {
			padding = 2
		}
	}

	// 2. padding 只能连续出现在末尾，避免用错误扣减绕过上限。
	contentEnd := len(data) - padding
	if strings.Contains(data[:contentEnd], "=") {
		return 0, false
	}

	// 3. 先除后乘不会在可构造字符串的 int 长度范围内溢出。
	decodedSize := len(data)/4*3 - padding
	if decodedSize <= 0 {
		return 0, false
	}
	return decodedSize, true
}

// supportedGeminiImageMediaType 判断媒体类型是否属于 Gemini 图片白名单。
func supportedGeminiImageMediaType(mediaType string) bool {
	// 1. GIF 不在本阶段 Gemini 内联图片能力范围内。
	switch mediaType {
	case "image/jpeg", "image/png", "image/webp", "image/heic", "image/heif":
		return true
	default:
		return false
	}
}

// invalidImageSourceError 构造不包含图片地址或数据的固定错误。
func invalidImageSourceError() error {
	// 1. 固定错误只标识协议字段，避免泄露图片正文。
	return requestConversionError(
		modelapi.ConversionCodeUnsupportedValue,
		"messages",
		"image source is not supported by the selected provider",
	)
}

// convertHistoricalFunctionCalls 转换一个 assistant 轮次的函数调用。
func convertHistoricalFunctionCalls(
	calls []modelapi.ToolCall,
	knownIDs map[string]struct{},
	names map[string]string,
) ([]Part, error) {
	// 1. 先确定本轮是否已经携带任意真实思考签名。
	hasRealSignature := false
	for _, call := range calls {
		if call.ThoughtSignature != "" {
			hasRealSignature = true
			break
		}
	}
	if hasRealSignature && len(calls) > 0 && calls[0].ThoughtSignature == "" {
		return nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"thought_signature must remain on the first signed function call",
		)
	}

	// 2. 按原顺序校验调用并保留参数对象和签名所属位置。
	parts := make([]Part, 0, len(calls))
	for callIndex, call := range calls {
		if strings.TrimSpace(call.ID) == "" ||
			strings.TrimSpace(call.ID) != call.ID ||
			!validFunctionName(call.Name) {
			return nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"tool call identity is invalid",
			)
		}
		if _, duplicate := knownIDs[call.ID]; duplicate {
			return nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"tool call identifiers must be unique",
			)
		}
		arguments, err := compactJSONObject(call.Arguments)
		if err != nil {
			return nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"tool call arguments must be a JSON object",
			)
		}
		if len(call.ThoughtSignature) > 64<<10 {
			return nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"thought_signature exceeds the size limit",
			)
		}
		signature := call.ThoughtSignature
		if !hasRealSignature && callIndex == 0 {
			signature = thoughtSignatureCompatibility
		}
		parts = append(parts, Part{
			FunctionCall: &FunctionCall{
				ID:   call.ID,
				Name: call.Name,
				Args: arguments,
			},
			ThoughtSignature: signature,
		})
		knownIDs[call.ID] = struct{}{}
		names[call.ID] = call.Name
	}
	return parts, nil
}

// convertToolResultTurn 合并紧邻函数结果和可选后续用户内容。
func convertToolResultTurn(
	messages []modelapi.Message,
	startIndex int,
	pendingNames map[string]string,
	inlineImageBytes *int,
) (Content, int, error) {
	// 1. 连续 tool 消息按调用方顺序成为 user 轮次最前面的 Part。
	parts := make([]Part, 0, len(pendingNames))
	messageIndex := startIndex
	for messageIndex < len(messages) &&
		messages[messageIndex].Role == modelapi.RoleTool {
		message := messages[messageIndex]
		if err := validateMessageShape(message); err != nil {
			return Content{}, startIndex, err
		}
		name, exists := pendingNames[message.ToolCallID]
		if !exists {
			return Content{}, startIndex, requestToolResultOrderError()
		}
		response, err := convertFunctionResponse(message, name)
		if err != nil {
			return Content{}, startIndex, err
		}
		parts = append(parts, Part{FunctionResponse: &response})
		delete(pendingNames, message.ToolCallID)
		messageIndex++
	}
	if len(pendingNames) != 0 {
		return Content{}, startIndex, requestToolResultOrderError()
	}

	// 2. 紧随结果组的普通 user 内容追加在所有函数结果之后。
	if messageIndex < len(messages) &&
		messages[messageIndex].Role == modelapi.RoleUser {
		if err := validateMessageShape(messages[messageIndex]); err != nil {
			return Content{}, startIndex, err
		}
		userParts, decodedBytes, err := convertUserParts(
			messages[messageIndex].Content,
			maxInlineImageBytes-*inlineImageBytes,
		)
		if err != nil {
			return Content{}, startIndex, err
		}
		if decodedBytes > maxInlineImageBytes-*inlineImageBytes {
			return Content{}, startIndex, invalidImageSourceError()
		}
		*inlineImageBytes += decodedBytes
		parts = append(parts, userParts...)
		messageIndex++
	}
	return Content{Role: "user", Parts: parts}, messageIndex, nil
}

// convertFunctionResponse 把规范化 tool 消息转换为 Gemini 函数结果。
func convertFunctionResponse(
	message modelapi.Message,
	functionName string,
) (FunctionResponse, error) {
	// 1. 结果必须引用已知调用且只包含一个或多个文本块。
	if strings.TrimSpace(message.ToolCallID) == "" ||
		strings.TrimSpace(message.ToolCallID) != message.ToolCallID ||
		!validFunctionName(functionName) ||
		len(message.Content) == 0 {
		return FunctionResponse{}, requestToolResultOrderError()
	}
	var result strings.Builder
	for _, part := range message.Content {
		if part.Kind != modelapi.ContentPartText || part.Text == "" {
			return FunctionResponse{}, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"tool result must contain text content",
			)
		}
		result.WriteString(part.Text)
	}

	// 2. 始终把调用方文本包装到 result 字符串，避免误解其 JSON 语义。
	response, err := json.Marshal(struct {
		// Result 是保持原值的工具执行文本。
		Result string `json:"result"`
	}{Result: result.String()})
	if err != nil {
		return FunctionResponse{}, requestConversionError(
			modelapi.ConversionCodeInvalidRequest,
			"messages",
			"tool result could not be encoded",
		)
	}
	return FunctionResponse{
		ID:       message.ToolCallID,
		Name:     functionName,
		Response: response,
	}, nil
}

// requestToolResultOrderError 构造不反射函数标识的固定顺序错误。
func requestToolResultOrderError() error {
	// 1. 固定说明同时覆盖间隔消息、旧调用、重复结果和结果缺失。
	return requestConversionError(
		modelapi.ConversionCodeUnsupportedValue,
		"messages",
		"tool results must immediately and completely follow the assistant tool calls",
	)
}

// appendMergedContent 追加轮次并合并相邻同角色内容。
func appendMergedContent(contents []Content, role string, parts []Part) []Content {
	// 1. 相邻同角色轮次直接追加 Part，保持每个 Part 的相对顺序。
	if len(contents) > 0 && contents[len(contents)-1].Role == role {
		contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, parts...)
		return contents
	}
	return append(contents, Content{Role: role, Parts: parts})
}

// validFinalUserTurn 判断末轮是否满足普通文本或函数结果例外。
func validFinalUserTurn(content Content) bool {
	// 1. 纯函数结果轮次属于完整工具闭环例外。
	hasOrdinaryPart := false
	for _, part := range content.Parts {
		if part.FunctionResponse == nil {
			hasOrdinaryPart = true
			break
		}
	}
	if !hasOrdinaryPart && len(content.Parts) > 0 {
		return true
	}

	// 2. 只要合并了普通 user 内容，就必须至少包含非全空白文本。
	for _, part := range content.Parts {
		if part.Text != nil && strings.TrimSpace(*part.Text) != "" {
			return true
		}
	}
	return false
}

// validateMessageShape 防御手工构造消息中的角色字段残留。
func validateMessageShape(message modelapi.Message) error {
	// 1. 每个角色只允许自身协议字段携带值。
	switch message.Role {
	case modelapi.RoleSystem, modelapi.RoleDeveloper:
		if len(message.Content) == 0 ||
			len(message.ToolCalls) != 0 ||
			message.ToolCallID != "" {
			return invalidMessageShapeError()
		}
	case modelapi.RoleUser:
		if len(message.Content) == 0 ||
			len(message.ToolCalls) != 0 ||
			message.ToolCallID != "" {
			return invalidMessageShapeError()
		}
	case modelapi.RoleAssistant:
		if message.ToolCallID != "" {
			return invalidMessageShapeError()
		}
	case modelapi.RoleTool:
		if len(message.Content) == 0 || len(message.ToolCalls) != 0 {
			return invalidMessageShapeError()
		}
	default:
		return invalidMessageShapeError()
	}
	return nil
}

// invalidMessageShapeError 构造不暴露消息内容的固定结构错误。
func invalidMessageShapeError() error {
	// 1. 参数名与说明均为固定协议文本。
	return requestConversionError(
		modelapi.ConversionCodeUnsupportedValue,
		"messages",
		"message contains fields that do not match its role",
	)
}

// convertTools 转换函数声明与函数选择策略。
func convertTools(
	sourceTools []modelapi.Tool,
	sourceChoice modelapi.ToolChoice,
	parallelToolCalls *bool,
) ([]Tool, *ToolConfig, error) {
	// 1. 显式禁止并行无法无损映射到 Gemini GenerateContent。
	if parallelToolCalls != nil && !*parallelToolCalls {
		return nil, nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"parallel_tool_calls",
			"parallel_tool_calls false is not supported by the selected provider",
		)
	}
	if parallelToolCalls != nil &&
		(len(sourceTools) == 0 || sourceChoice.Kind == modelapi.ToolChoiceNone) {
		return nil, nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"parallel_tool_calls",
			"parallel_tool_calls requires enabled tools",
		)
	}

	// 2. 每个工具名称必须唯一，Schema 必须是严格 JSON 对象。
	declarations := make([]FunctionDeclaration, 0, len(sourceTools))
	knownNames := make(map[string]struct{}, len(sourceTools))
	for _, sourceTool := range sourceTools {
		if !validFunctionName(sourceTool.Name) {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tools",
				"tool name is not supported by the selected provider",
			)
		}
		if _, duplicate := knownNames[sourceTool.Name]; duplicate {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tools",
				"tool names must be unique",
			)
		}
		if strings.TrimSpace(sourceTool.Description) == "" {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tools",
				"tool description is required by the selected provider",
			)
		}
		schema, err := compactJSONObject(sourceTool.InputSchema)
		if err != nil {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tools",
				"tool parameters must be a JSON object",
			)
		}
		if !schemaDeclaresObject(schema) {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tools",
				"tool parameters must explicitly declare object type",
			)
		}
		knownNames[sourceTool.Name] = struct{}{}
		declarations = append(declarations, FunctionDeclaration{
			Name:                 sourceTool.Name,
			Description:          sourceTool.Description,
			ParametersJSONSchema: schema,
		})
	}

	// 3. 没有函数声明时只接受规范化 none 策略并省略工具配置。
	if len(declarations) == 0 {
		if sourceChoice.Kind != modelapi.ToolChoiceNone {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tool_choice",
				"tool_choice requires at least one function tool",
			)
		}
		return nil, nil, nil
	}

	// 4. 映射 AUTO、ANY、NONE 和指定名称策略。
	config := &ToolConfig{}
	switch sourceChoice.Kind {
	case modelapi.ToolChoiceAuto:
		config.FunctionCallingConfig.Mode = "AUTO"
	case modelapi.ToolChoiceRequired:
		config.FunctionCallingConfig.Mode = "ANY"
	case modelapi.ToolChoiceNone:
		config.FunctionCallingConfig.Mode = "NONE"
	case modelapi.ToolChoiceNamed:
		if !validFunctionName(sourceChoice.Name) {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tool_choice",
				"tool_choice must reference an available function tool",
			)
		}
		if _, exists := knownNames[sourceChoice.Name]; !exists {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tool_choice",
				"tool_choice must reference an available function tool",
			)
		}
		config.FunctionCallingConfig.Mode = "ANY"
		config.FunctionCallingConfig.AllowedFunctionNames = []string{sourceChoice.Name}
	default:
		return nil, nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"tool_choice",
			"tool_choice is not supported by the selected provider",
		)
	}
	return []Tool{{FunctionDeclarations: declarations}}, config, nil
}

// schemaDeclaresObject 判断 JSON Schema 根层是否明确声明 object 字符串类型。
func schemaDeclaresObject(schema json.RawMessage) bool {
	// 1. compactJSONObject 已经完成严格对象校验，此处只读取根层 type。
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(schema, &fields); err != nil || fields == nil {
		return false
	}
	rawType, exists := fields["type"]
	if !exists {
		return false
	}

	// 2. 本阶段不接受联合类型数组或其他 JSON Schema 根类型。
	var schemaType string
	if err := json.Unmarshal(rawType, &schemaType); err != nil {
		return false
	}
	return schemaType == "object"
}

// validFunctionName 判断函数名是否满足 Gemini 白名单。
func validFunctionName(name string) bool {
	// 1. 空值、外围空白和超长名称全部拒绝。
	if name == "" || len(name) > maxFunctionNameBytes ||
		strings.TrimSpace(name) != name {
		return false
	}

	// 2. 每个字节只能属于 Google 公共函数名安全集合。
	for index := 0; index < len(name); index++ {
		current := name[index]
		if !isASCIIAlphaNumeric(current) &&
			current != '_' &&
			current != ':' &&
			current != '.' &&
			current != '-' {
			return false
		}
	}
	return true
}

// requestConversionError 构造不包含请求原文的稳定规范化错误。
func requestConversionError(
	code modelapi.ConversionErrorCode,
	param string,
	message string,
) error {
	// 1. 所有调用点只传入固定字段名和固定说明。
	return &modelapi.ConversionError{Code: code, Param: param, Message: message}
}
