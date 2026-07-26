package httpx

import (
	"encoding/json"
	"net/http"

	"aster-gateway/internal/apierror"
)

// errorEnvelope 是所有 API 错误响应的顶层 JSON 包装结构。
type errorEnvelope struct {
	// Error 保存稳定的公开错误内容。
	Error errorBody `json:"error"`
}

// errorBody 定义客户端可见的错误码和消息。
type errorBody struct {
	// Code 是供客户端分支判断的稳定错误码。
	Code string `json:"code"`
	// Message 是不包含内部实现细节的公开提示。
	Message string `json:"message"`
}

// WriteJSON 写入带有固定 Content-Type 的 JSON 响应和指定状态码。
func WriteJSON(w http.ResponseWriter, status int, value any) {
	// 1. 在写入状态码前设置响应类型，确保客户端按 UTF-8 JSON 解析。
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// 2. 响应头已经提交，编码失败只能由上层日志或连接状态处理。
	_ = json.NewEncoder(w).Encode(value)
}

// WriteRawJSON 写入已经完成协议校验的原始 JSON 响应。
func WriteRawJSON(w http.ResponseWriter, status int, body []byte) {
	// 1. 在提交状态前声明 UTF-8 JSON，调用方负责设置缓存策略。
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// 2. 正文已经在上游边界完整缓冲并校验，因此可以一次性写入。
	_, _ = w.Write(body)
}

// WriteError 仅序列化错误的公开部分，未知错误会被自动脱敏。
func WriteError(w http.ResponseWriter, err error) {
	// 1. 将领域错误或未知错误转换为稳定的公开三元组。
	status, code, message := apierror.Public(err)
	// 2. 使用统一错误信封输出，避免各接口出现不同错误结构。
	WriteJSON(w, status, errorEnvelope{Error: errorBody{Code: code, Message: message}})
}
