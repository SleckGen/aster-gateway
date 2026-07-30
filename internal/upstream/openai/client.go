package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"aster-gateway/internal/provider"
)

// 上游响应和诊断字段边界常量防止异常服务耗尽资源。
const (
	// maxResponseBytes 是模型列表成功响应允许的最大字节数。
	maxResponseBytes = 2 << 20
	// maxErrorResponseBytes 是错误对象解析允许的最大字节数。
	maxErrorResponseBytes = 64 << 10
	// maxDiagnosticTokenBytes 是上游诊断标识允许的最大字节数。
	maxDiagnosticTokenBytes = 128
	// defaultEventStreamIdleTimeout 是简化构造器使用的事件空闲时限。
	defaultEventStreamIdleTimeout = time.Minute
	// defaultEventStreamMaxDuration 是简化构造器使用的单次流最大时长。
	defaultEventStreamMaxDuration = 10 * time.Minute
	// defaultEventStreamOpenTimeout 是简化构造器使用的连接建立时限。
	defaultEventStreamOpenTimeout = 15 * time.Second
)

// errResponseTooLarge 表示上游响应正文超过当前操作允许的硬上限。
var errResponseTooLarge = errors.New("upstream response exceeds limit")

// HTTPDoer 抽象发送单个 HTTP 请求所需的最小能力。
type HTTPDoer interface {
	// Do 发送请求并返回响应；实现必须遵守请求 Context，并在取消后解除阻塞。
	Do(*http.Request) (*http.Response, error)
}

// Client 调用 OpenAI 官方 API 并验证响应契约。
type Client struct {
	// httpClient 是带超时和重定向策略的请求执行器。
	httpClient HTTPDoer
	// streamHTTPClient 是不使用短请求总超时的流式请求执行器。
	streamHTTPClient HTTPDoer
	// userAgent 标识当前网关版本但不包含渠道或凭据信息。
	userAgent string
	// streamOpenTimeout 限制连接、请求写入和响应头返回的完整打开阶段。
	streamOpenTimeout time.Duration
	// streamIdleTimeout 限制等待下一个完整 SSE 事件的最长时间。
	streamIdleTimeout time.Duration
	// streamMaxDuration 限制单次流式请求的完整生命周期。
	streamMaxDuration time.Duration
}

// ClientOptions 描述 OpenAI 适配器的普通请求和流式请求边界。
type ClientOptions struct {
	// HTTPClient 执行模型发现和非流式请求。
	HTTPClient HTTPDoer
	// StreamHTTPClient 执行不受短请求总时限约束的流式请求。
	StreamHTTPClient HTTPDoer
	// UserAgent 标识当前网关版本。
	UserAgent string
	// StreamOpenTimeout 限制流式请求获得响应头前的完整打开阶段。
	StreamOpenTimeout time.Duration
	// StreamIdleTimeout 限制两个完整 SSE 事件之间的等待时间。
	StreamIdleTimeout time.Duration
	// StreamMaxDuration 限制单次 SSE 流的最大存活时间。
	StreamMaxDuration time.Duration
}

// modelsEnvelope 是官方模型列表的顶层响应结构。
type modelsEnvelope struct {
	// Object 必须固定为 list。
	Object string `json:"object"`
	// Data 延迟解析以区分缺失、null 和合法数组。
	Data json.RawMessage `json:"data"`
}

// upstreamErrorEnvelope 只接收允许用于分类的错误字段。
type upstreamErrorEnvelope struct {
	// Error 包含官方错误对象。
	Error struct {
		// Type 是机器可读错误类型。
		Type string `json:"type"`
		// Code 是可能为字符串或数值的机器可读错误码。
		Code any `json:"code"`
	} `json:"error"`
}

// NewHTTPClient 创建带总超时且拒绝重定向的生产上游客户端。
func NewHTTPClient(timeout time.Duration) *http.Client {
	// ErrUseLastResponse 保留首个重定向响应但绝不向目标地址转发 Authorization。
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: rejectRedirect,
	}
}

// NewStreamingHTTPClient 创建保护连接与响应头阶段且拒绝重定向的流式上游客户端。
func NewStreamingHTTPClient(stageTimeout time.Duration) *http.Client {
	// 1. 克隆标准 Transport，保留代理、连接池、TLS 和 HTTP/2 的安全默认行为。
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// 2. 同步限制新连接和 TLS 握手，并单独限制请求写完后的响应头等待。
	transport.DialContext = (&net.Dialer{
		Timeout:   stageTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.TLSHandshakeTimeout = stageTimeout
	transport.ResponseHeaderTimeout = stageTimeout
	return &http.Client{
		Transport:     transport,
		CheckRedirect: rejectRedirect,
	}
}

// NewClient 使用同一执行器和安全流式默认值创建 OpenAI 适配器。
func NewClient(httpClient HTTPDoer, userAgent string) (*Client, error) {
	// 简化构造器保留既有调用方式，生产启动流程使用完整选项构造器。
	return NewClientWithOptions(ClientOptions{
		HTTPClient:        httpClient,
		StreamHTTPClient:  httpClient,
		UserAgent:         userAgent,
		StreamOpenTimeout: defaultEventStreamOpenTimeout,
		StreamIdleTimeout: defaultEventStreamIdleTimeout,
		StreamMaxDuration: defaultEventStreamMaxDuration,
	})
}

// NewClientWithOptions 校验普通和流式依赖后创建 OpenAI 适配器。
func NewClientWithOptions(options ClientOptions) (*Client, error) {
	// 1. 两类请求执行器必须在服务启动阶段完整注入。
	if options.HTTPClient == nil {
		return nil, errors.New("OpenAI HTTP client must not be nil")
	}
	if options.StreamHTTPClient == nil {
		return nil, errors.New("OpenAI streaming HTTP client must not be nil")
	}
	// 2. User-Agent 必须是可安全写入 HTTP 头的非空 ASCII 文本。
	userAgent := strings.TrimSpace(options.UserAgent)
	if userAgent == "" || !validHeaderValue(userAgent) {
		return nil, errors.New("OpenAI User-Agent must be a printable ASCII value")
	}
	// 3. 流式打开、空闲和总时限必须为正，且总时限不能早于单次空闲时限。
	if options.StreamOpenTimeout <= 0 {
		return nil, errors.New("OpenAI stream open timeout must be positive")
	}
	if options.StreamIdleTimeout <= 0 {
		return nil, errors.New("OpenAI stream idle timeout must be positive")
	}
	if options.StreamMaxDuration < options.StreamIdleTimeout {
		return nil, errors.New("OpenAI stream maximum duration must not be shorter than idle timeout")
	}
	return &Client{
		httpClient:        options.HTTPClient,
		streamHTTPClient:  options.StreamHTTPClient,
		userAgent:         userAgent,
		streamOpenTimeout: options.StreamOpenTimeout,
		streamIdleTimeout: options.StreamIdleTimeout,
		streamMaxDuration: options.StreamMaxDuration,
	}, nil
}

// rejectRedirect 阻止携带内部凭据的请求跟随任意上游重定向。
func rejectRedirect(_ *http.Request, _ []*http.Request) error {
	// 保留首个重定向响应供安全分类，同时不向目标地址发送 Authorization。
	return http.ErrUseLastResponse
}

// ListModels 使用渠道 API Key 读取并规范化当前可访问模型。
func (c *Client) ListModels(ctx context.Context, channel provider.ResolvedChannel) ([]Model, error) {
	// 1. 只接受 OpenAI 渠道和非空内部凭据。
	if channel.Channel.Provider != provider.KindOpenAI {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	if channel.Credential == "" {
		return nil, &Error{Kind: ErrAuthentication}
	}
	// 2. 构造无查询参数和请求体的官方模型列表请求。
	endpoint, err := modelsEndpoint(channel.Channel.BaseURL)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	request.Header.Set("Authorization", "Bearer "+channel.Credential)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", c.userAgent)

	// 3. 发送请求并把网络与超时失败转换为稳定分类。
	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, classifyRequestError(ctx, err)
	}
	if contextErr := requestContextError(ctx); contextErr != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return nil, contextErr
	}
	defer response.Body.Close()

	// 4. 非 200 响应只提取经过限制的机器可读诊断字段。
	if response.StatusCode != http.StatusOK {
		return nil, readUpstreamError(ctx, response)
	}
	// 5. 读取带硬上限的成功响应。
	body, err := readLimited(response.Body, maxResponseBytes)
	if err != nil {
		return nil, classifyBodyReadError(ctx, err)
	}
	if contextErr := requestContextError(ctx); contextErr != nil {
		return nil, contextErr
	}
	// 6. 解析顶层对象并拒绝尾随 JSON。
	var envelope modelsEnvelope
	if err := decodeSingleJSON(body, &envelope); err != nil ||
		envelope.Object != "list" ||
		len(envelope.Data) == 0 ||
		bytes.Equal(bytes.TrimSpace(envelope.Data), []byte("null")) {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	// 7. 校验每个模型字段，按 ID 去重并稳定排序。
	var upstreamModels []Model
	if err := json.Unmarshal(envelope.Data, &upstreamModels); err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	models := make([]Model, 0, len(upstreamModels))
	seen := make(map[string]struct{}, len(upstreamModels))
	for _, model := range upstreamModels {
		if model.ID == "" || model.Object != "model" || model.Created < 0 || model.OwnedBy == "" {
			return nil, &Error{Kind: ErrInvalidResponse}
		}
		if _, exists := seen[model.ID]; exists {
			continue
		}
		seen[model.ID] = struct{}{}
		models = append(models, model)
	}
	sort.Slice(models, func(i, j int) bool {
		return models[i].ID < models[j].ID
	})
	return models, nil
}

// readUpstreamError 将非成功状态转换为安全上游错误。
func readUpstreamError(ctx context.Context, response *http.Response) error {
	// 1. 按状态码确定不依赖响应正文的稳定分类。
	kind := ErrInvalidResponse
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		kind = ErrAuthentication
	case response.StatusCode == http.StatusTooManyRequests:
		kind = ErrRateLimited
	case response.StatusCode == http.StatusRequestTimeout ||
		response.StatusCode == http.StatusGatewayTimeout:
		kind = ErrTimeout
	case response.StatusCode >= 500:
		kind = ErrUnavailable
	}
	// 2. 请求标识必须符合安全令牌限制才允许进入日志错误。
	upstreamErr := &Error{
		Kind:       kind,
		StatusCode: response.StatusCode,
		RequestID:  safeDiagnosticToken(response.Header.Get("x-request-id")),
	}
	// 3. 错误正文解析失败不改变已经确定的分类。
	body, err := readLimited(response.Body, maxErrorResponseBytes)
	if err != nil {
		// 已经收到 HTTP 状态时保留状态分类，但正文读取超时仍遵守总超时契约。
		if isTimeout(ctx, err) {
			upstreamErr.Kind = ErrTimeout
		}
		return upstreamErr
	}
	var envelope upstreamErrorEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return upstreamErr
	}
	upstreamErr.Type = safeDiagnosticToken(envelope.Error.Type)
	upstreamErr.Code = safeDiagnosticToken(errorCodeString(envelope.Error.Code))
	return upstreamErr
}

// readLimited 读取最多 limit 字节并拒绝超限内容。
func readLimited(source io.Reader, limit int64) ([]byte, error) {
	// 多读取一个字节用于可靠区分恰好达到上限和已经超限。
	body, err := io.ReadAll(io.LimitReader(source, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errResponseTooLarge
	}
	return body, nil
}

// modelsEndpoint 使用 URL 结构追加模型路径，并拒绝可能改变路径语义的查询或片段。
func modelsEndpoint(baseURL string) (string, error) {
	// 统一委托给通用官方 API 端点构造器。
	return apiEndpoint(baseURL, "models")
}

// apiEndpoint 使用受信根地址和固定相对路径构造官方 API 端点。
func apiEndpoint(baseURL, relativePath string) (string, error) {
	// 1. 即使渠道来自内部服务，也在发送凭据前再次验证 URL 结构和固定路径。
	parsed, err := url.Parse(baseURL)
	if err != nil ||
		parsed.Scheme != "https" ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", errors.New("invalid OpenAI base URL")
	}
	// 2. JoinPath 在路径层追加固定相对路径，避免字符串拼接改变查询或片段。
	return parsed.JoinPath(relativePath).String(), nil
}

// classifyRequestError 把普通请求发送失败转换为稳定错误并保留调用方取消语义。
func classifyRequestError(ctx context.Context, err error) error {
	// 1. 父上下文状态优先，避免把下游主动取消误计为渠道故障。
	if contextErr := requestContextError(ctx); contextErr != nil {
		return contextErr
	}
	// 2. 网络超时与其他传输失败分别映射为超时和不可用。
	if isTimeout(ctx, err) {
		return &Error{Kind: ErrTimeout}
	}
	return &Error{Kind: ErrUnavailable}
}

// classifyBodyReadError 把成功响应正文读取失败转换为稳定上游错误分类。
func classifyBodyReadError(ctx context.Context, err error) error {
	// 1. 父上下文取消或截止必须先于底层读取错误完成分类。
	if contextErr := requestContextError(ctx); contextErr != nil {
		return contextErr
	}
	// 2. 响应超限属于契约错误，超时和其他传输读取错误分别归类。
	switch {
	case errors.Is(err, errResponseTooLarge):
		return &Error{Kind: ErrInvalidResponse}
	case isTimeout(ctx, err):
		return &Error{Kind: ErrTimeout}
	default:
		return &Error{Kind: ErrUnavailable}
	}
}

// requestContextError 返回普通请求父上下文对应的稳定终止语义。
func requestContextError(ctx context.Context) error {
	// 1. 主动取消原样返回，使 HTTP 层可以静默结束而不触发故障转移。
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	// 2. 父截止时间仍属于可公开映射的上游超时。
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &Error{Kind: ErrTimeout}
	}
	return nil
}

// decodeSingleJSON 解码单个 JSON 值并拒绝尾随内容。
func decodeSingleJSON(body []byte, destination any) error {
	// 1. 解析主 JSON 值，同时允许官方未来增加未知字段。
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	// 2. 第二次解码必须得到 EOF。
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON")
		}
		return err
	}
	return nil
}

// isTimeout 判断请求失败是否由上下文或网络超时导致。
func isTimeout(ctx context.Context, err error) bool {
	// 上下文截止时间和实现 net.Error 的超时都映射为同一分类。
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

// safeDiagnosticToken 只保留短 ASCII 机器标识，拒绝任意上游文本进入日志。
func safeDiagnosticToken(value string) string {
	// 长度、空白和允许字符必须全部满足。
	if value == "" || len(value) > maxDiagnosticTokenBytes {
		return ""
	}
	for _, character := range value {
		if !((character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '_' ||
			character == '-' ||
			character == '.') {
			return ""
		}
	}
	return value
}

// errorCodeString 把允许的字符串或数值错误码转换为候选诊断标识。
func errorCodeString(value any) string {
	// JSON 数值默认解码为 float64，只接受无小数整数。
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10)
		}
	}
	return ""
}

// validHeaderValue 判断 User-Agent 是否只包含可打印 ASCII。
func validHeaderValue(value string) bool {
	// 控制字符和非 ASCII 字节会导致请求头不稳定，因此启动时拒绝。
	for _, character := range value {
		if character < 0x20 || character > 0x7e {
			return false
		}
	}
	return true
}
