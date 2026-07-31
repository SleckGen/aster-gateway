package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
)

// ParseChatCompletion 从非流式 Chat Completions 成功响应提取累计用量。
func ParseChatCompletion(body []byte) (Metrics, error) {
	// 1. 顶层必须是单个对象且包含唯一 usage 字段。
	fields, err := decodeObject(body)
	if err != nil {
		return Metrics{}, ErrInvalidMetrics
	}
	rawUsage, exists := fields["usage"]
	if !exists {
		return Metrics{}, ErrInvalidMetrics
	}
	// 2. Chat 使用 prompt/completion 命名，额外明细字段保持忽略。
	return parseMetrics(rawUsage, "prompt_tokens", "completion_tokens")
}

// ParseResponse 从非流式 Responses 成功对象提取累计用量。
func ParseResponse(body []byte) (Metrics, error) {
	// 1. 顶层必须是单个对象且包含唯一 usage 字段。
	fields, err := decodeObject(body)
	if err != nil {
		return Metrics{}, ErrInvalidMetrics
	}
	rawUsage, exists := fields["usage"]
	if !exists {
		return Metrics{}, ErrInvalidMetrics
	}
	// 2. Responses 使用 input/output 命名，额外明细字段保持忽略。
	return parseMetrics(rawUsage, "input_tokens", "output_tokens")
}

// ChatStreamUsage 保存一个聊天 SSE 事件中可选的用量和事件形态。
type ChatStreamUsage struct {
	// Metrics 是用量块携带的累计令牌数；普通事件为 nil。
	Metrics *Metrics
	// UsageOnly 表示事件 choices 为空且只承担最终用量传递职责。
	UsageOnly bool
}

// ParseChatStreamEvent 解析完整 Chat SSE 事件中的可选累计用量。
func ParseChatStreamEvent(rawEvent []byte) (ChatStreamUsage, error) {
	// 1. 注释、控制事件和 [DONE] 不携带 JSON 用量。
	payload, hasData, err := eventPayload(rawEvent)
	if err != nil {
		return ChatStreamUsage{}, ErrInvalidMetrics
	}
	if !hasData || string(bytes.TrimSpace(payload)) == "[DONE]" {
		return ChatStreamUsage{}, nil
	}

	// 2. 普通数据事件必须是对象；usage 缺失时无需额外处理。
	fields, err := decodeObject(payload)
	if err != nil {
		return ChatStreamUsage{}, ErrInvalidMetrics
	}
	rawUsage, exists := fields["usage"]
	if !exists {
		return ChatStreamUsage{}, nil
	}
	metrics, err := parseMetrics(rawUsage, "prompt_tokens", "completion_tokens")
	if err != nil {
		return ChatStreamUsage{}, err
	}

	// 3. 只有明确的空 choices 数组才可以在未请求用量时从下游事件序列隐藏。
	rawChoices, exists := fields["choices"]
	if !exists {
		return ChatStreamUsage{}, ErrInvalidMetrics
	}
	var choices []json.RawMessage
	if err := json.Unmarshal(rawChoices, &choices); err != nil || choices == nil {
		return ChatStreamUsage{}, ErrInvalidMetrics
	}
	return ChatStreamUsage{Metrics: &metrics, UsageOnly: len(choices) == 0}, nil
}

// ResponseTerminalUsage 保存一个 Responses 终止事件的结算要求。
type ResponseTerminalUsage struct {
	// Terminal 表示当前事件是否结束 Responses 流。
	Terminal bool
	// Metrics 是可选累计用量；失败和 error 终止可能没有用量。
	Metrics *Metrics
	// Model 是终止 Response 对象报告的实际上游模型名。
	Model string
}

// ParseResponseStreamEvent 解析 Responses SSE 事件的终止类型和可选用量。
func ParseResponseStreamEvent(rawEvent []byte) (ResponseTerminalUsage, error) {
	// 1. 没有 data 的事件不参与 Responses 语义终止。
	payload, hasData, err := eventPayload(rawEvent)
	if err != nil {
		return ResponseTerminalUsage{}, ErrInvalidMetrics
	}
	if !hasData {
		return ResponseTerminalUsage{}, nil
	}
	fields, err := decodeObject(payload)
	if err != nil {
		return ResponseTerminalUsage{}, ErrInvalidMetrics
	}
	eventType, err := requiredString(fields, "type")
	if err != nil {
		return ResponseTerminalUsage{}, ErrInvalidMetrics
	}

	// 2. 非终止事件不需要读取可能仍不完整的 Response 对象。
	terminal := eventType == "response.completed" ||
		eventType == "response.incomplete" ||
		eventType == "response.failed" ||
		eventType == "error"
	if !terminal {
		return ResponseTerminalUsage{}, nil
	}
	if eventType == "error" {
		return ResponseTerminalUsage{Terminal: true}, nil
	}

	// 3. 生命周期终止事件从内嵌 response.usage 读取 Responses 命名的计数。
	rawResponse, exists := fields["response"]
	if !exists {
		return ResponseTerminalUsage{}, ErrInvalidMetrics
	}
	responseFields, err := decodeObject(rawResponse)
	if err != nil {
		return ResponseTerminalUsage{}, ErrInvalidMetrics
	}
	rawUsage, exists := responseFields["usage"]
	if !exists || bytes.Equal(bytes.TrimSpace(rawUsage), []byte("null")) {
		// response.failed 允许在没有形成可计费用量时释放预留。
		if eventType == "response.failed" {
			return ResponseTerminalUsage{Terminal: true}, nil
		}
		return ResponseTerminalUsage{}, ErrInvalidMetrics
	}
	metrics, err := parseMetrics(rawUsage, "input_tokens", "output_tokens")
	if err != nil {
		return ResponseTerminalUsage{}, err
	}
	model, err := requiredString(responseFields, "model")
	if err != nil {
		return ResponseTerminalUsage{}, ErrInvalidMetrics
	}
	return ResponseTerminalUsage{Terminal: true, Metrics: &metrics, Model: model}, nil
}

// parseMetrics 从唯一用量对象读取两类计数并验证总量守恒。
func parseMetrics(raw []byte, inputField, outputField string) (Metrics, error) {
	// 1. 用量必须是对象且三个核心字段都必须存在。
	fields, err := decodeObject(raw)
	if err != nil {
		return Metrics{}, ErrInvalidMetrics
	}
	input, err := parseCount(fields[inputField])
	if err != nil {
		return Metrics{}, ErrInvalidMetrics
	}
	output, err := parseCount(fields[outputField])
	if err != nil {
		return Metrics{}, ErrInvalidMetrics
	}
	total, err := parseCount(fields["total_tokens"])
	if err != nil {
		return Metrics{}, ErrInvalidMetrics
	}

	// 2. Metrics.Valid 使用减法验证范围和输入输出总量守恒。
	metrics := Metrics{InputTokens: input, OutputTokens: output, TotalTokens: total}
	if !metrics.Valid() {
		return Metrics{}, ErrInvalidMetrics
	}
	return metrics, nil
}

// parseCount 严格解析没有符号、小数或指数的非负 JSON 整数。
func parseCount(raw []byte) (int64, error) {
	// 1. 缺失、空值、负号、字符串、小数和指数全部在字符边界拒绝。
	value := bytes.TrimSpace(raw)
	if len(value) == 0 {
		return 0, ErrInvalidMetrics
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return 0, ErrInvalidMetrics
		}
	}
	// 2. 多位整数不允许前导零，保持与 JSON 数字语法一致。
	if len(value) > 1 && value[0] == '0' {
		return 0, ErrInvalidMetrics
	}
	parsed, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil || parsed > MaxTokenCount {
		return 0, ErrInvalidMetrics
	}
	return parsed, nil
}

// eventPayload 按 SSE 规则拼接一个完整事件的全部 data 行。
func eventPayload(rawEvent []byte) ([]byte, bool, error) {
	// 1. 每个 data 行去除一个可选空格，多行之间用换行连接。
	dataLines := make([][]byte, 0, 1)
	for _, rawLine := range bytes.Split(rawEvent, []byte{'\n'}) {
		line := bytes.TrimSuffix(rawLine, []byte{'\r'})
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		colon := bytes.IndexByte(line, ':')
		fieldName := line
		fieldValue := []byte{}
		if colon >= 0 {
			fieldName = line[:colon]
			fieldValue = line[colon+1:]
			if len(fieldValue) > 0 && fieldValue[0] == ' ' {
				fieldValue = fieldValue[1:]
			}
		}
		if string(fieldName) == "data" {
			dataLines = append(dataLines, append([]byte(nil), fieldValue...))
		}
	}
	if len(dataLines) == 0 {
		return nil, false, nil
	}
	return bytes.Join(dataLines, []byte{'\n'}), true, nil
}

// decodeObject 解析一个没有重复字段或尾随数据的 JSON 对象。
func decodeObject(body []byte) (map[string]json.RawMessage, error) {
	// 1. 首个令牌必须是对象起始符。
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, ok := token.(json.Delim)
	if !ok || delimiter != '{' {
		return nil, errors.New("usage value must be an object")
	}

	// 2. 逐字段保存原始 JSON，并显式拒绝重复键。
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyToken.(string)
		if !ok || strings.TrimSpace(key) == "" {
			return nil, errors.New("usage object key is invalid")
		}
		if _, exists := fields[key]; exists {
			return nil, errors.New("usage object contains duplicate field")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, errors.New("usage object is incomplete")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("usage object has trailing data")
	}
	return fields, nil
}

// requiredString 读取对象中必需的非空字符串。
func requiredString(fields map[string]json.RawMessage, name string) (string, error) {
	// 1. 字段必须存在并解码为清理后非空的字符串。
	raw, exists := fields[name]
	if !exists {
		return "", ErrInvalidMetrics
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
		return "", ErrInvalidMetrics
	}
	return value, nil
}
