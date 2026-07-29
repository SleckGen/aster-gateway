package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// 严格 JSON 检查边界防止异常深度和重复对象键产生歧义。
const (
	// maxJSONDepth 是 Anthropic 请求与响应允许的最大容器嵌套深度。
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
