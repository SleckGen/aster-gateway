package observability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"time"
)

// traceContextKey 是请求上下文中 Trace 的私有键类型。
type traceContextKey struct{}

// Trace 保存当前服务端跨度的 W3C Trace Context 标识。
type Trace struct {
	// traceID 是贯穿一次分布式调用的 128 位小写十六进制标识。
	traceID string
	// spanID 是当前 Aster Gateway 服务端跨度的 64 位小写十六进制标识。
	spanID string
	// flags 保存 W3C trace-flags，并在下游调用中继续传播。
	flags string
}

// TraceID 返回当前调用链标识；空 Trace 返回空字符串。
func (t Trace) TraceID() string {
	return t.traceID
}

// SpanID 返回当前服务端跨度标识；空 Trace 返回空字符串。
func (t Trace) SpanID() string {
	return t.spanID
}

// Traceparent 返回可发送到下游的 W3C traceparent 值。
func (t Trace) Traceparent() string {
	// 只有完整标识才允许生成传播头，避免发送半成品链路信息。
	if t.traceID == "" || t.spanID == "" || t.flags == "" {
		return ""
	}
	return "00-" + t.traceID + "-" + t.spanID + "-" + t.flags
}

// StartServerTrace 验证入站 traceparent，并创建当前服务端跨度上下文。
func StartServerTrace(ctx context.Context, incoming string, random io.Reader) (context.Context, Trace, error) {
	// 1. 缺少上下文或随机源时使用安全默认值。
	if ctx == nil {
		ctx = context.Background()
	}
	if random == nil {
		random = rand.Reader
	}

	// 2. 合法入站头只复用 trace ID 和 flags，不复用调用方 span ID。
	traceID, _, flags, valid := parseTraceparent(incoming)
	if !valid {
		var err error
		traceID, err = randomHex(random, 16)
		if err != nil {
			return ctx, Trace{}, err
		}
		// 当前版本没有外部跨度导出器，因此新链路默认标记为未采样。
		flags = "00"
	}

	// 3. 每次入站请求始终生成独立服务端 span ID。
	spanID, err := randomHex(random, 8)
	if err != nil {
		return ctx, Trace{}, err
	}
	trace := Trace{traceID: traceID, spanID: spanID, flags: flags}
	return context.WithValue(ctx, traceContextKey{}, trace), trace, nil
}

// FromContext 返回上下文中的服务端 Trace 和存在标记。
func FromContext(ctx context.Context) (Trace, bool) {
	// nil 上下文没有链路信息。
	if ctx == nil {
		return Trace{}, false
	}
	trace, ok := ctx.Value(traceContextKey{}).(Trace)
	return trace, ok && trace.Traceparent() != ""
}

// Transport 为上游 HTTP 调用注入子跨度，并记录低基数调用指标。
type Transport struct {
	// Base 是实际执行请求的底层传输；为空时使用 http.DefaultTransport。
	Base http.RoundTripper
	// Provider 是固定服务商名称，最终会由 Metrics 再次归一化。
	Provider string
	// Metrics 接收上游结果和耗时；为空时不影响实际调用。
	Metrics *Metrics
	// Random 用于生成子 span ID；为空时使用密码学随机源。
	Random io.Reader
	// Now 提供可测试的当前时间；为空时使用 time.Now。
	Now func() time.Time
}

// RoundTrip 克隆请求、传播链路上下文、执行上游调用并记录结果。
func (t *Transport) RoundTrip(request *http.Request) (*http.Response, error) {
	// 1. 选择无副作用的默认依赖，并在任何情况下保留原请求对象。
	base := http.DefaultTransport
	provider := "unknown"
	var metrics *Metrics
	random := io.Reader(rand.Reader)
	now := time.Now
	if t != nil {
		if t.Base != nil {
			base = t.Base
		}
		provider = t.Provider
		metrics = t.Metrics
		if t.Random != nil {
			random = t.Random
		}
		if t.Now != nil {
			now = t.Now
		}
	}
	started := now()

	// 2. 只有存在完整服务端 Trace 且子标识生成成功时才注入传播头。
	outbound := request
	if request != nil {
		if parent, ok := FromContext(request.Context()); ok {
			if childSpanID, err := randomHex(random, 8); err == nil {
				child := Trace{traceID: parent.traceID, spanID: childSpanID, flags: parent.flags}
				outbound = request.Clone(request.Context())
				outbound.Header = request.Header.Clone()
				if outbound.Header == nil {
					outbound.Header = make(http.Header)
				}
				outbound.Header.Set("traceparent", child.Traceparent())
			}
		}
	}

	// 3. 指标失败不应改变网络结果；传输错误单独归类为 network_error。
	response, err := base.RoundTrip(outbound)
	outcome := upstreamOutcome(response, err)
	metrics.UpstreamCompleted(provider, outcome, now().Sub(started))
	return response, err
}

// WrapHTTPClient 克隆 HTTP 客户端并安装可观测传输，不修改调用方实例。
func WrapHTTPClient(client *http.Client, provider string, metrics *Metrics) *http.Client {
	// 1. nil 客户端从标准库安全默认值开始构造。
	if client == nil {
		client = &http.Client{}
	}
	// 2. 值复制保留 Timeout、CheckRedirect、Jar 等现有行为。
	wrapped := *client
	wrapped.Transport = &Transport{
		Base:     client.Transport,
		Provider: provider,
		Metrics:  metrics,
	}
	return &wrapped
}

// parseTraceparent 严格解析 W3C 00 版本的固定长度传播头。
func parseTraceparent(value string) (traceID, parentSpanID, flags string, ok bool) {
	// 1. 00 版本必须是 55 字符，并在标准位置使用连接符。
	value = strings.TrimSpace(value)
	if len(value) != 55 || value[2] != '-' || value[35] != '-' || value[52] != '-' || value[:2] != "00" {
		return "", "", "", false
	}
	traceID = value[3:35]
	parentSpanID = value[36:52]
	flags = value[53:55]
	// 2. 标识和 flags 必须为小写或大写十六进制，随后统一转为小写。
	if !validHex(traceID, 16) || !validHex(parentSpanID, 8) || !validHex(flags, 1) {
		return "", "", "", false
	}
	traceID = strings.ToLower(traceID)
	parentSpanID = strings.ToLower(parentSpanID)
	flags = strings.ToLower(flags)
	// 3. W3C 明确禁止全零 trace ID 与 parent ID。
	if allZero(traceID) || allZero(parentSpanID) {
		return "", "", "", false
	}
	return traceID, parentSpanID, flags, true
}

// randomHex 读取固定长度随机字节并拒绝 W3C 不允许的全零标识。
func randomHex(random io.Reader, byteLength int) (string, error) {
	// raw 是本次标识的固定长度二进制缓冲区。
	raw := make([]byte, byteLength)
	if _, err := io.ReadFull(random, raw); err != nil {
		return "", err
	}
	encoded := hex.EncodeToString(raw)
	if allZero(encoded) {
		return "", io.ErrUnexpectedEOF
	}
	return encoded, nil
}

// validHex 验证字符串是否恰好编码指定数量的字节。
func validHex(value string, byteLength int) bool {
	if len(value) != byteLength*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// allZero 判断十六进制标识是否全部为零。
func allZero(value string) bool {
	return strings.Trim(value, "0") == ""
}

// upstreamOutcome 把响应或错误收敛到固定上游结果枚举。
func upstreamOutcome(response *http.Response, err error) string {
	if err != nil {
		return "network_error"
	}
	if response == nil {
		return "network_error"
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return "server_error"
	}
	if response.StatusCode >= http.StatusBadRequest {
		return "client_error"
	}
	return "success"
}
