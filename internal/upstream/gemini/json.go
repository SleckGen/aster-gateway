package gemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// 严格 JSON 检查边界防止异常深度和重复对象键产生歧义。
const (
	// maxJSONDepth 是 Gemini 请求与响应允许的最大容器嵌套深度。
	maxJSONDepth = 256
)

// 严格 JSON 内部错误只描述固定结构问题，不包含原始正文。
var (
	// errDuplicateJSONField 表示任意对象层级包含重复键。
	errDuplicateJSONField = errors.New("JSON object contains a duplicate field")
	// errJSONDepthExceeded 表示 JSON 容器嵌套超过安全上限。
	errJSONDepthExceeded = errors.New("JSON nesting depth exceeds limit")
)

// validateJSONNoDuplicateFields 校验单个 JSON 值并拒绝任意层级重复键。
func validateJSONNoDuplicateFields(raw []byte) error {
	// 1. UseNumber 避免检查大整数时发生 float64 精度转换。
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	firstToken, err := decoder.Token()
	if err != nil {
		return err
	}

	// 2. 递归消费完整值，并对每个对象维护独立字段集合。
	if err := walkStrictJSONValue(decoder, firstToken, 0); err != nil {
		return err
	}

	// 3. 完整值之后必须直接到达 EOF，拒绝拼接值和尾随内容。
	trailingToken, trailingErr := decoder.Token()
	if trailingErr == nil || trailingToken != nil {
		return errors.New("unexpected trailing JSON")
	}
	if !errors.Is(trailingErr, io.EOF) {
		return trailingErr
	}
	return nil
}

// walkStrictJSONValue 递归消费一个 JSON 值并检查对象字段唯一性。
func walkStrictJSONValue(
	decoder *json.Decoder,
	token any,
	depth int,
) error {
	// 1. 标量无需递归，容器进入前先限制嵌套深度。
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return nil
	}
	if depth > maxJSONDepth {
		return errJSONDepthExceeded
	}

	// 2. 对象逐项检查字段唯一性，并递归校验每个字段值。
	switch delimiter {
	case '{':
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
				return errDuplicateJSONField
			}
			seenFields[fieldName] = struct{}{}
			valueToken, err := decoder.Token()
			if err != nil {
				return err
			}
			if err := walkStrictJSONValue(decoder, valueToken, depth+1); err != nil {
				return err
			}
		}
		closingToken, err := decoder.Token()
		if err != nil || closingToken != json.Delim('}') {
			return errors.New("JSON object is not closed")
		}
	case '[':
		// 3. 数组按顺序递归校验所有元素。
		for decoder.More() {
			valueToken, err := decoder.Token()
			if err != nil {
				return err
			}
			if err := walkStrictJSONValue(decoder, valueToken, depth+1); err != nil {
				return err
			}
		}
		closingToken, err := decoder.Token()
		if err != nil || closingToken != json.Delim(']') {
			return errors.New("JSON array is not closed")
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	return nil
}

// compactJSONObject 校验原始 JSON 为对象并返回不共享输入的紧凑副本。
func compactJSONObject(raw json.RawMessage) (json.RawMessage, error) {
	// 1. 外围字符必须明确表示对象，避免 map 解码接受 null。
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

	// 2. Compact 保留成员顺序，同时消除无意义空白。
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return nil, ErrInvalidRequest
	}
	return append(json.RawMessage(nil), compacted.Bytes()...), nil
}

// decodeRawObject 把一个严格 JSON 对象解码为原始字段映射。
func decodeRawObject(raw []byte) (map[string]json.RawMessage, error) {
	// 1. 先执行全层级重复字段和单值检查。
	if err := validateJSONNoDuplicateFields(raw); err != nil {
		return nil, err
	}

	// 2. 顶层必须是非 null 对象。
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("JSON value is not an object")
	}
	return fields, nil
}
