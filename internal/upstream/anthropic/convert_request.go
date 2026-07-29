package anthropic

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/url"
	"strings"

	"aster-gateway/internal/modelapi"
)

// ConvertChatRequest 把规范化聊天请求转换为 Anthropic Messages 原生请求。
func ConvertChatRequest(request modelapi.ChatRequest) (MessagesRequest, error) {
	// 1. 防御手工构造的规范化值，避免整数溢出或空核心字段进入上游。
	model := strings.TrimSpace(request.Model)
	if model == "" {
		return MessagesRequest{}, requestConversionError(
			modelapi.ConversionCodeMissingRequired,
			"model",
			"model is required",
		)
	}
	if request.MaxTokens <= 0 || request.MaxTokens > int64(math.MaxInt) {
		return MessagesRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"max_completion_tokens",
			"token limit must be a supported positive integer",
		)
	}
	if len(request.Messages) == 0 {
		return MessagesRequest{}, requestConversionError(
			modelapi.ConversionCodeMissingRequired,
			"messages",
			"messages is required",
		)
	}

	// 2. 提升开头的系统类消息，并按原始顺序转换其文本块。
	system := make([]ContentBlock, 0)
	messages := make([]MessageRequest, 0, len(request.Messages))
	dialogStarted := false
	knownToolCalls := make(map[string]struct{})
	for messageIndex := 0; messageIndex < len(request.Messages); messageIndex++ {
		// message 是当前尚未被工具结果用户轮次合并的规范化消息。
		message := request.Messages[messageIndex]
		switch message.Role {
		case modelapi.RoleSystem, modelapi.RoleDeveloper:
			if dialogStarted {
				return MessagesRequest{}, requestConversionError(
					modelapi.ConversionCodeUnsupportedValue,
					"messages",
					"system and developer messages must appear before the conversation",
				)
			}
			blocks, err := convertTextParts(message.Content, false)
			if err != nil {
				return MessagesRequest{}, err
			}
			system = append(system, blocks...)
		case modelapi.RoleUser:
			dialogStarted = true
			blocks, err := convertMessageParts(message.Content, true)
			if err != nil {
				return MessagesRequest{}, err
			}
			messages = append(messages, MessageRequest{Role: "user", Content: blocks})
		case modelapi.RoleAssistant:
			dialogStarted = true
			blocks, err := convertMessageParts(message.Content, false)
			if err != nil {
				return MessagesRequest{}, err
			}
			// pendingToolCalls 只保存当前 assistant 轮次必须紧邻完成的调用。
			pendingToolCalls := make(map[string]struct{}, len(message.ToolCalls))
			for _, toolCall := range message.ToolCalls {
				block, convertErr := convertHistoricalToolCall(toolCall)
				if convertErr != nil {
					return MessagesRequest{}, convertErr
				}
				if _, duplicate := knownToolCalls[toolCall.ID]; duplicate {
					return MessagesRequest{}, requestConversionError(
						modelapi.ConversionCodeUnsupportedValue,
						"messages",
						"tool call identifiers must be unique",
					)
				}
				knownToolCalls[toolCall.ID] = struct{}{}
				pendingToolCalls[toolCall.ID] = struct{}{}
				blocks = append(blocks, block)
			}
			if len(blocks) == 0 {
				return MessagesRequest{}, requestConversionError(
					modelapi.ConversionCodeUnsupportedValue,
					"messages",
					"assistant message must contain content or tool calls",
				)
			}
			messages = append(messages, MessageRequest{Role: "assistant", Content: blocks})
			if len(pendingToolCalls) > 0 {
				// 工具结果和紧随其后的 user 内容合并为一个以 tool_result 开头的用户轮次。
				resultTurn, nextMessageIndex, resultErr := convertImmediateToolResultTurn(
					request.Messages,
					messageIndex+1,
					pendingToolCalls,
				)
				if resultErr != nil {
					return MessagesRequest{}, resultErr
				}
				messages = append(messages, resultTurn)
				messageIndex = nextMessageIndex - 1
			}
		case modelapi.RoleTool:
			// 未被前一个 assistant 分支消费的 tool 消息不是紧邻结果。
			return MessagesRequest{}, requestToolResultOrderError()
		default:
			return MessagesRequest{}, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"message role is not supported by the selected provider",
			)
		}
	}
	if len(messages) == 0 {
		return MessagesRequest{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"messages must contain at least one conversation message",
		)
	}

	// 3. 转换当前请求可用的工具及其选择策略。
	tools, toolChoice, err := convertTools(
		request.Tools,
		request.ToolChoice,
		request.ParallelToolCalls,
	)
	if err != nil {
		return MessagesRequest{}, err
	}

	// 4. 复制采样和停止参数，防止返回值与调用方切片共享可变元素。
	temperature, err := copyUnitInterval(request.Temperature, "temperature")
	if err != nil {
		return MessagesRequest{}, err
	}
	topP, err := copyUnitInterval(request.TopP, "top_p")
	if err != nil {
		return MessagesRequest{}, err
	}
	stopSequences := make([]string, 0, len(request.StopSequences))
	for _, sequence := range request.StopSequences {
		if sequence == "" {
			return MessagesRequest{}, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"stop",
				"stop sequence must not be empty",
			)
		}
		stopSequences = append(stopSequences, sequence)
	}

	// 5. IncludeUsage 只控制网关下游输出，不能进入 Anthropic 原生请求。
	return MessagesRequest{
		Model:         model,
		MaxTokens:     int(request.MaxTokens),
		Messages:      messages,
		System:        system,
		Stream:        request.Stream,
		Temperature:   temperature,
		TopP:          topP,
		StopSequences: stopSequences,
		Tools:         tools,
		ToolChoice:    toolChoice,
	}, nil
}

// convertImmediateToolResultTurn 合并紧邻的并行工具结果和可选后续用户内容。
func convertImmediateToolResultTurn(
	sourceMessages []modelapi.Message,
	startIndex int,
	pendingToolCalls map[string]struct{},
) (MessageRequest, int, error) {
	// 1. 连续 tool 消息按调用方顺序成为用户轮次最前面的 tool_result 块。
	blocks := make([]ContentBlock, 0, len(pendingToolCalls))
	messageIndex := startIndex
	for messageIndex < len(sourceMessages) &&
		sourceMessages[messageIndex].Role == modelapi.RoleTool {
		message := sourceMessages[messageIndex]
		if _, exists := pendingToolCalls[message.ToolCallID]; !exists {
			return MessageRequest{}, startIndex, requestToolResultOrderError()
		}
		block, err := convertToolResult(message)
		if err != nil {
			return MessageRequest{}, startIndex, err
		}
		delete(pendingToolCalls, message.ToolCallID)
		blocks = append(blocks, block)
		messageIndex++
	}

	// 2. 当前 assistant 的所有并行调用都必须由这组连续结果完整响应。
	if len(pendingToolCalls) > 0 {
		return MessageRequest{}, startIndex, requestToolResultOrderError()
	}

	// 3. 紧随结果组的普通 user 内容追加在所有 tool_result 之后，保留目标协议顺序。
	if messageIndex < len(sourceMessages) &&
		sourceMessages[messageIndex].Role == modelapi.RoleUser {
		userBlocks, err := convertMessageParts(
			sourceMessages[messageIndex].Content,
			true,
		)
		if err != nil {
			return MessageRequest{}, startIndex, err
		}
		blocks = append(blocks, userBlocks...)
		messageIndex++
	}
	return MessageRequest{Role: "user", Content: blocks}, messageIndex, nil
}

// requestToolResultOrderError 构造不反射工具标识的固定结果顺序错误。
func requestToolResultOrderError() error {
	// 1. 固定错误说明同时覆盖间隔消息、旧调用、重复结果和结果缺失。
	return requestConversionError(
		modelapi.ConversionCodeUnsupportedValue,
		"messages",
		"tool results must immediately and completely follow the assistant tool calls",
	)
}

// convertTextParts 把只允许文本的规范化内容转换为 Anthropic 内容块。
func convertTextParts(parts []modelapi.ContentPart, allowEmpty bool) ([]ContentBlock, error) {
	// 1. 系统和工具结果文本必须至少包含一个内容块。
	if len(parts) == 0 && !allowEmpty {
		return nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"message text content must not be empty",
		)
	}
	blocks := make([]ContentBlock, 0, len(parts))
	for _, part := range parts {
		// 2. 非文本内容不能进入只接受文本的协议位置。
		if part.Kind != modelapi.ContentPartText || part.Text == "" {
			return nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"message content cannot be converted to text",
			)
		}
		blocks = append(blocks, ContentBlock{Type: "text", Text: part.Text})
	}
	return blocks, nil
}

// convertMessageParts 把文本和允许位置的图片转换为 Anthropic 内容块。
func convertMessageParts(
	parts []modelapi.ContentPart,
	allowImages bool,
) ([]ContentBlock, error) {
	// 1. assistant 可由工具调用单独形成消息，因此空内容在调用方组合后再校验。
	blocks := make([]ContentBlock, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case modelapi.ContentPartText:
			if part.Text == "" {
				return nil, requestConversionError(
					modelapi.ConversionCodeUnsupportedValue,
					"messages",
					"message text content must not be empty",
				)
			}
			blocks = append(blocks, ContentBlock{Type: "text", Text: part.Text})
		case modelapi.ContentPartImage:
			if !allowImages {
				return nil, requestConversionError(
					modelapi.ConversionCodeUnsupportedValue,
					"messages",
					"image content is only supported in user messages",
				)
			}
			source, err := convertImageSource(part.Image)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, ContentBlock{Type: "image", Source: &source})
		default:
			return nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"messages",
				"message content type is not supported by the selected provider",
			)
		}
	}
	if len(blocks) == 0 && allowImages {
		return nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"user message content must not be empty",
		)
	}
	return blocks, nil
}

// convertImageSource 把规范化图片来源转换为 Anthropic 图片来源。
func convertImageSource(source modelapi.ImageSource) (ImageSource, error) {
	// 1. URL 来源只保留解析器已经确认的绝对地址。
	switch source.Kind {
	case modelapi.ImageSourceURL:
		parsedURL, err := url.Parse(source.URL)
		if err != nil ||
			(parsedURL.Scheme != "http" && parsedURL.Scheme != "https") ||
			parsedURL.Hostname() == "" ||
			parsedURL.User != nil ||
			strings.TrimSpace(source.URL) != source.URL {
			return ImageSource{}, invalidImageSourceError()
		}
		return ImageSource{Type: "url", URL: parsedURL.String()}, nil
	case modelapi.ImageSourceBase64:
		if !supportedAnthropicImageMediaType(source.MediaType) ||
			strings.TrimSpace(source.Data) == "" {
			return ImageSource{}, invalidImageSourceError()
		}
		decoded, err := base64.StdEncoding.DecodeString(source.Data)
		if err != nil || len(decoded) == 0 {
			return ImageSource{}, invalidImageSourceError()
		}
		return ImageSource{
			Type:      "base64",
			MediaType: source.MediaType,
			Data:      source.Data,
		}, nil
	default:
		return ImageSource{}, invalidImageSourceError()
	}
}

// supportedAnthropicImageMediaType 判断媒体类型是否属于 Messages 图片白名单。
func supportedAnthropicImageMediaType(mediaType string) bool {
	// 1. 与规范化解析器保持相同的四种 Anthropic 公共图片格式。
	switch mediaType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

// invalidImageSourceError 构造不包含图片地址或数据的固定转换错误。
func invalidImageSourceError() error {
	// 1. 固定错误只标识协议字段，不暴露远程地址或 base64 内容。
	return requestConversionError(
		modelapi.ConversionCodeUnsupportedValue,
		"messages",
		"image source is not supported by the selected provider",
	)
}

// convertHistoricalToolCall 把历史 assistant 工具调用转换为 tool_use 内容块。
func convertHistoricalToolCall(call modelapi.ToolCall) (ContentBlock, error) {
	// 1. 标识、名称和对象参数都必须完整且不会通过裁剪改变语义。
	if strings.TrimSpace(call.ID) == "" ||
		strings.TrimSpace(call.Name) == "" ||
		strings.TrimSpace(call.ID) != call.ID ||
		strings.TrimSpace(call.Name) != call.Name {
		return ContentBlock{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"tool call identity is invalid",
		)
	}
	arguments, err := normalizeJSONObject(call.Arguments)
	if err != nil {
		return ContentBlock{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"tool call arguments must be a JSON object",
		)
	}
	return ContentBlock{
		Type:  "tool_use",
		ID:    call.ID,
		Name:  call.Name,
		Input: arguments,
	}, nil
}

// convertToolResult 把规范化 tool 消息转换为 Anthropic tool_result 内容块。
func convertToolResult(message modelapi.Message) (ContentBlock, error) {
	// 1. 结果必须引用非空调用标识并只包含文本内容。
	if strings.TrimSpace(message.ToolCallID) == "" ||
		strings.TrimSpace(message.ToolCallID) != message.ToolCallID {
		return ContentBlock{}, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"messages",
			"tool_call_id must be a non-empty string",
		)
	}
	blocks, err := convertTextParts(message.Content, false)
	if err != nil {
		return ContentBlock{}, err
	}

	// 2. 单文本结果使用字符串，多文本结果使用内容块数组以保留块边界。
	var content json.RawMessage
	if len(blocks) == 1 {
		content, err = json.Marshal(blocks[0].Text)
	} else {
		content, err = json.Marshal(blocks)
	}
	if err != nil {
		return ContentBlock{}, requestConversionError(
			modelapi.ConversionCodeInvalidRequest,
			"messages",
			"tool result could not be encoded",
		)
	}
	return ContentBlock{
		Type:      "tool_result",
		ToolUseID: message.ToolCallID,
		Content:   content,
	}, nil
}

// convertTools 转换工具定义、工具选择和并行调用设置。
func convertTools(
	sourceTools []modelapi.Tool,
	sourceChoice modelapi.ToolChoice,
	parallelToolCalls *bool,
) ([]Tool, *ToolChoice, error) {
	// 1. none 明确禁用本次工具，同时拒绝没有适用对象的并行开关。
	if sourceChoice.Kind == modelapi.ToolChoiceNone {
		if parallelToolCalls != nil {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"parallel_tool_calls",
				"parallel_tool_calls requires enabled tools",
			)
		}
		return nil, nil, nil
	}
	if len(sourceTools) == 0 {
		return nil, nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"tool_choice",
			"tool_choice requires at least one function tool",
		)
	}

	// 2. 工具名称必须唯一，Schema 必须保持 JSON 对象语义。
	tools := make([]Tool, 0, len(sourceTools))
	knownNames := make(map[string]struct{}, len(sourceTools))
	for _, sourceTool := range sourceTools {
		if strings.TrimSpace(sourceTool.Name) == "" ||
			strings.TrimSpace(sourceTool.Name) != sourceTool.Name {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tools",
				"tool name must be a non-empty string",
			)
		}
		if _, duplicate := knownNames[sourceTool.Name]; duplicate {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tools",
				"tool names must be unique",
			)
		}
		knownNames[sourceTool.Name] = struct{}{}
		inputSchema, err := normalizeJSONObject(sourceTool.InputSchema)
		if err != nil {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tools",
				"tool parameters must be a JSON object",
			)
		}
		tools = append(tools, Tool{
			Name:        sourceTool.Name,
			Description: sourceTool.Description,
			InputSchema: inputSchema,
		})
	}

	// 3. 规范化工具选择映射到 Anthropic auto、any 或 tool。
	choice := &ToolChoice{}
	switch sourceChoice.Kind {
	case modelapi.ToolChoiceAuto:
		choice.Type = "auto"
	case modelapi.ToolChoiceRequired:
		choice.Type = "any"
	case modelapi.ToolChoiceNamed:
		if _, exists := knownNames[sourceChoice.Name]; !exists {
			return nil, nil, requestConversionError(
				modelapi.ConversionCodeUnsupportedValue,
				"tool_choice",
				"tool_choice must reference an available function tool",
			)
		}
		choice.Type = "tool"
		choice.Name = sourceChoice.Name
	default:
		return nil, nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			"tool_choice",
			"tool_choice is not supported by the selected provider",
		)
	}

	// 4. false 映射为禁止并行；true 沿用 Anthropic 默认并行行为。
	if parallelToolCalls != nil && !*parallelToolCalls {
		choice.DisableParallelToolUse = true
	}
	return tools, choice, nil
}

// copyUnitInterval 复制并验证范围为零到一的浮点参数。
func copyUnitInterval(value *float64, paramName string) (*float64, error) {
	// 1. 空指针保留字段省略语义。
	if value == nil {
		return nil, nil
	}
	if math.IsNaN(*value) || math.IsInf(*value, 0) ||
		*value < 0 || *value > 1 {
		return nil, requestConversionError(
			modelapi.ConversionCodeUnsupportedValue,
			paramName,
			"sampling parameter must be between zero and one",
		)
	}
	copied := *value
	return &copied, nil
}

// normalizeJSONObject 校验并紧凑编码一个 JSON 对象。
func normalizeJSONObject(raw json.RawMessage) (json.RawMessage, error) {
	// 1. 外围首尾字符必须明确表示对象，避免 map 解码接受 null。
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, ErrInvalidRequest
	}
	if err := validateJSONNoDuplicateFields(trimmed); err != nil {
		return nil, ErrInvalidRequest
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
		return nil, ErrInvalidRequest
	}

	// 2. 紧凑编码保留成员顺序，并复制到独立返回切片。
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return nil, ErrInvalidRequest
	}
	return append(json.RawMessage(nil), compacted.Bytes()...), nil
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
