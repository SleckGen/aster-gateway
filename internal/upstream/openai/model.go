// Package openai 实现 OpenAI 官方 REST API 的安全上游适配器。
package openai

import (
	"errors"
	"strconv"
)

// Model 描述 OpenAI 模型列表返回的公开模型元数据。
type Model struct {
	// ID 是可以在后续模型请求中引用的模型标识。
	ID string `json:"id"`
	// Object 是官方固定的 model 对象类型。
	Object string `json:"object"`
	// Created 是模型创建时间的 Unix 秒数。
	Created int64 `json:"created"`
	// OwnedBy 是拥有该模型的组织标识。
	OwnedBy string `json:"owned_by"`
}

// 上游请求稳定错误分类用于 HTTP 层映射，错误文本不包含凭据和响应原文。
var (
	// ErrAuthentication 表示上游拒绝 API Key 或访问权限。
	ErrAuthentication = errors.New("OpenAI authentication failed")
	// ErrRateLimited 表示上游模型发现请求受到速率限制。
	ErrRateLimited = errors.New("OpenAI request was rate limited")
	// ErrTimeout 表示上游请求超过上下文或客户端时限。
	ErrTimeout = errors.New("OpenAI request timed out")
	// ErrUnavailable 表示无法连接上游或上游服务端失败。
	ErrUnavailable = errors.New("OpenAI service is unavailable")
	// ErrInvalidResponse 表示上游状态或响应结构不符合契约。
	ErrInvalidResponse = errors.New("invalid OpenAI response")
)

// Error 保存可以安全记录的上游失败元数据。
type Error struct {
	// Kind 是稳定错误分类。
	Kind error
	// StatusCode 是上游 HTTP 状态码；网络错误时为零。
	StatusCode int
	// RequestID 是经过字符和长度约束的上游请求标识。
	RequestID string
	// Type 是经过约束的上游机器可读错误类型。
	Type string
	// Code 是经过约束的上游机器可读错误码。
	Code string
}

// Error 实现 error 接口并只组合安全诊断字段。
func (e *Error) Error() string {
	// 固定分类始终存在，其他字段按可用性附加。
	message := e.Kind.Error()
	if e.StatusCode != 0 {
		message += " (status " + statusText(e.StatusCode)
		if e.RequestID != "" {
			message += ", request_id " + e.RequestID
		}
		if e.Type != "" {
			message += ", type " + e.Type
		}
		if e.Code != "" {
			message += ", code " + e.Code
		}
		message += ")"
	}
	return message
}

// Unwrap 返回稳定分类供 errors.Is 匹配。
func (e *Error) Unwrap() error {
	// Kind 不包含上游响应正文或凭据。
	return e.Kind
}

// statusText 把 HTTP 状态码转换为十进制且不引入额外依赖。
func statusText(status int) string {
	// 状态码范围很小，直接委托标准整数格式化。
	return strconv.Itoa(status)
}
