package app

import (
	"errors"
	"net/http"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/httpx"
)

// decodeManagementJSON 统一解码管理接口 JSON，并写入稳定的媒体类型或格式错误。
func decodeManagementJSON(w http.ResponseWriter, r *http.Request, destination any) bool {
	// 1. 严格解码器负责媒体类型、大小、未知字段和单一 JSON 值约束。
	err := httpx.DecodeJSON(w, r, destination)
	if err == nil {
		return true
	}
	// 2. 媒体类型错误使用 415，正文超限使用 413，其他格式和字段错误继续使用 400。
	if errors.Is(err, httpx.ErrUnsupportedMediaType) {
		httpx.WriteError(w, apierror.New(
			http.StatusUnsupportedMediaType,
			apierror.CodeUnsupportedMediaType,
			"content type must be application/json",
		))
		return false
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		httpx.WriteError(w, apierror.New(
			http.StatusRequestEntityTooLarge,
			apierror.CodeRequestTooLarge,
			"request body is too large",
		))
		return false
	}
	httpx.WriteError(w, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, "invalid request body"))
	return false
}
