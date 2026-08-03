// Package httpx 提供严格的 HTTP JSON 请求解码和统一响应工具。
package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
)

// maxJSONBodyBytes 限制单个 JSON 请求体最大为 1 MiB，防止无界内存消耗。
const maxJSONBodyBytes = 1 << 20

// ErrUnsupportedMediaType 表示请求未声明合法的 application/json 媒体类型。
var ErrUnsupportedMediaType = errors.New("request content type must be application/json")

// DecodeJSON 在限定请求体大小后严格解码一个 JSON 值，并拒绝未知字段和尾随内容。
func DecodeJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	// 1. 在读取正文前严格解析媒体类型，允许 charset 等合法参数但拒绝缺失或伪装类型。
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return ErrUnsupportedMediaType
	}
	// 2. 在读取前设置硬上限，超限时由 net/http 返回明确错误。
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	// 3. 创建严格解码器，避免客户端悄悄提交未支持的字段。
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	// 4. 解码业务请求对象，保留具体错误供上层统一映射。
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	// 5. 第二次解码必须到达 EOF，从而拒绝多个 JSON 值或尾随数据。
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain one JSON value")
		}
		return err
	}
	return nil
}
