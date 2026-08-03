package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"aster-gateway/internal/apierror"
	"aster-gateway/internal/httpx"
	"aster-gateway/internal/observability"
)

// requestMetadataKey 是请求上下文中审计元数据的私有键类型。
type requestMetadataKey struct{}

// requestMetadata 保存处理器逐步补充的非敏感请求关联信息。
type requestMetadata struct {
	// requestID 是响应头和审计事件共享的随机关联 ID。
	requestID string
	// sourceIP 是直接 TCP 连接来源的规范化 IP。
	sourceIP string
	// actorUserID 是认证成功后建立的可信用户 ID。
	actorUserID string
	// apiTokenID 是模型接口验证成功后的下游令牌 ID。
	apiTokenID string
	// subjectType 是本次写操作影响的固定资源类型。
	subjectType string
	// subjectID 是本次写操作影响的公开资源 ID。
	subjectID string
}

// withRequestMetadata 为每个请求生成关联 ID、链路跨度、来源地址并设置响应头。
func withRequestMetadata(logger *slog.Logger, next http.Handler) http.Handler {
	// 返回闭包以确保所有路由包括 404 都获得请求关联信息。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. 使用密码学随机数生成与凭据无关的 128 位关联 ID。
		requestID, err := newRequestID(rand.Reader)
		if err != nil {
			logger.Error("request ID generation failed", "error", err)
			httpx.WriteError(w, apierror.New(http.StatusInternalServerError, apierror.CodeInternal, "internal server error"))
			return
		}
		// 2. 合法入站 traceparent 只继承 trace ID；当前服务始终生成新的 span ID。
		traceContext, trace, err := observability.StartServerTrace(
			r.Context(),
			r.Header.Get("traceparent"),
			rand.Reader,
		)
		if err != nil {
			logger.Error("trace context generation failed", "error", err)
			httpx.WriteError(w, apierror.New(http.StatusInternalServerError, apierror.CodeInternal, "internal server error"))
			return
		}
		metadata := &requestMetadata{
			requestID: requestID,
			sourceIP:  sourceIP(r.RemoteAddr),
		}
		// 3. 两种响应标识分别服务于单请求审计和跨服务调用链，不接受客户端覆盖。
		w.Header().Set("X-Request-ID", requestID)
		w.Header().Set("traceparent", trace.Traceparent())
		ctx := context.WithValue(traceContext, requestMetadataKey{}, metadata)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// newRequestID 从指定随机源读取 128 位并编码为固定小写十六进制。
func newRequestID(random io.Reader) (string, error) {
	// ReadFull 防止短读取生成低熵标识。
	var raw [16]byte
	if _, err := io.ReadFull(random, raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// sourceIP 从 RemoteAddr 解析直接连接来源且不信任代理转发头。
func sourceIP(remoteAddress string) string {
	// 1. 常规服务器连接使用 host:port；分离失败时兼容测试中的裸 IP。
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddress))
	if err != nil {
		host = strings.TrimSpace(remoteAddress)
	}
	// 2. IPv6 zone 只用于链路本地寻址，不进入持久化规范地址。
	if zoneIndex := strings.LastIndex(host, "%"); zoneIndex >= 0 {
		host = host[:zoneIndex]
	}
	parsed := net.ParseIP(host)
	if parsed == nil {
		return "unknown"
	}
	return parsed.String()
}

// metadataFrom 返回当前请求的可变元数据；缺少中间件时返回 nil。
func metadataFrom(r *http.Request) *requestMetadata {
	if r == nil {
		return nil
	}
	metadata, _ := r.Context().Value(requestMetadataKey{}).(*requestMetadata)
	return metadata
}

// requestSourceIP 返回限流使用的规范来源地址。
func requestSourceIP(r *http.Request) string {
	if metadata := metadataFrom(r); metadata != nil {
		return metadata.sourceIP
	}
	return sourceIP(r.RemoteAddr)
}

// setAuditActor 记录已经通过认证的可信用户 ID。
func setAuditActor(r *http.Request, userID string) {
	if metadata := metadataFrom(r); metadata != nil {
		metadata.actorUserID = userID
	}
}

// setAuditAPIToken 记录有效令牌及其所属用户，供模型调用审计关联。
func setAuditAPIToken(r *http.Request, tokenID, userID string) {
	if metadata := metadataFrom(r); metadata != nil {
		metadata.apiTokenID = tokenID
		metadata.actorUserID = userID
	}
}

// setAuditSubject 记录管理写操作成功创建或影响的资源。
func setAuditSubject(r *http.Request, subjectType, subjectID string) {
	if metadata := metadataFrom(r); metadata != nil {
		metadata.subjectType = subjectType
		metadata.subjectID = subjectID
	}
}
