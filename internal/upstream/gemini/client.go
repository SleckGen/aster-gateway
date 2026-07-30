package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"aster-gateway/internal/modelapi"
	"aster-gateway/internal/provider"
)

// Gemini 非流式 HTTP 边界限制成功正文和错误诊断正文的内存占用。
const (
	// maxGenerateContentResponseBytes 是非流式成功响应允许的最大字节数。
	maxGenerateContentResponseBytes int64 = 16 << 20
	// maxGeminiErrorResponseBytes 是错误响应允许读取的最大字节数。
	maxGeminiErrorResponseBytes int64 = 64 << 10
)

// errGeminiResponseTooLarge 表示上游正文超过当前操作允许的硬上限。
var errGeminiResponseTooLarge = errors.New("Gemini upstream response exceeds limit")

// geminiHTTPDoer 抽象包内测试发送单个 Gemini HTTP 请求所需的最小能力。
type geminiHTTPDoer interface {
	// Do 发送请求并返回响应；实现必须遵守请求 Context。
	Do(*http.Request) (*http.Response, error)
}

// Client 调用 Gemini generateContent 并输出 OpenAI 兼容结果。
type Client struct {
	// httpClient 是保留调用方传输配置并强制安全策略的请求执行器。
	httpClient geminiHTTPDoer
	// userAgent 标识当前网关版本但不包含渠道或凭据信息。
	userAgent string
	// now 提供响应创建时间，测试可以注入固定时钟。
	now func() time.Time
}

// ClientOptions 描述 Gemini 非流式客户端的显式依赖。
type ClientOptions struct {
	// HTTPClient 提供传输和总超时；构造器会复制并覆盖 Cookie 与重定向策略。
	HTTPClient *http.Client
	// UserAgent 标识当前网关版本。
	UserAgent string
	// Now 提供当前时间；空值使用 time.Now。
	Now func() time.Time
}

// googleErrorEnvelope 只接收安全分类所需的 Google 标准错误字段。
type googleErrorEnvelope struct {
	// Error 保存 Google RPC 错误；Message 只用于完成解码且绝不返回或记录。
	Error struct {
		// Code 是上游重复提供的 HTTP 状态码，不用于覆盖真实响应状态。
		Code int `json:"code"`
		// Message 是禁止进入网关错误和日志的上游文本。
		Message string `json:"message"`
		// Status 是允许经过白名单后用于分类和诊断的 Google RPC 状态。
		Status string `json:"status"`
	} `json:"error"`
}

// NewHTTPClient 创建带总超时且拒绝重定向的生产上游客户端。
func NewHTTPClient(timeout time.Duration) *http.Client {
	// 1. 独立客户端不携带 Cookie，并保留首个重定向响应防止 API Key 被转发。
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// NewStreamingHTTPClient 创建只限制连接和响应头阶段且拒绝重定向的流式客户端。
func NewStreamingHTTPClient(stageTimeout time.Duration) *http.Client {
	// 1. 克隆标准传输，保留代理、连接池、TLS 和 HTTP/2 的安全默认行为。
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// 2. 分别限制新连接、TLS 握手和响应头等待，不设置会截断正文流的客户端总时限。
	transport.DialContext = (&net.Dialer{
		Timeout:   stageTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.TLSHandshakeTimeout = stageTimeout
	transport.ResponseHeaderTimeout = stageTimeout
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// NewClient 使用默认时钟创建强制拒绝重定向的 Gemini 非流式客户端。
func NewClient(httpClient *http.Client, userAgent string) (*Client, error) {
	// 1. 简化构造器委托完整选项构造器，避免两套校验规则。
	return NewClientWithOptions(ClientOptions{
		HTTPClient: httpClient,
		UserAgent:  userAgent,
		Now:        time.Now,
	})
}

// NewClientWithOptions 校验依赖并创建 Gemini 非流式客户端。
func NewClientWithOptions(options ClientOptions) (*Client, error) {
	// 1. 标准 HTTP 客户端必须在服务启动阶段完整注入。
	if options.HTTPClient == nil {
		return nil, errors.New("Gemini HTTP client must not be nil")
	}

	// 2. User-Agent 必须是可安全写入 HTTP 头的非空可打印 ASCII。
	userAgent := strings.TrimSpace(options.UserAgent)
	if userAgent == "" || !validGeminiHeaderValue(userAgent) {
		return nil, errors.New("Gemini User-Agent must be a printable ASCII value")
	}

	// 3. 复制调用方客户端并清除 Cookie、覆盖重定向策略，不修改原客户端。
	httpClient := *options.HTTPClient
	httpClient.Jar = nil
	httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	// 4. 空时钟使用标准实现，显式时钟原样保存供确定性测试使用。
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return newClientWithDoer(&httpClient, userAgent, now)
}

// newClientWithDoer 创建允许包内测试注入最小执行器的非流式客户端。
func newClientWithDoer(
	httpClient geminiHTTPDoer,
	userAgent string,
	now func() time.Time,
) (*Client, error) {
	// 1. 私有构造边界仍校验执行器，避免异常测试依赖产生空指针。
	if httpClient == nil {
		return nil, errors.New("Gemini HTTP client must not be nil")
	}

	// 2. 私有入口沿用公共构造器的 User-Agent 约束。
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" || !validGeminiHeaderValue(userAgent) {
		return nil, errors.New("Gemini User-Agent must be a printable ASCII value")
	}

	// 3. 空时钟保持与公共构造器一致的默认语义。
	if now == nil {
		now = time.Now
	}
	return &Client{
		httpClient: httpClient,
		userAgent:  userAgent,
		now:        now,
	}, nil
}

// CreateChatCompletion 转换规范化请求并执行一次非流式 Gemini 调用。
func (c *Client) CreateChatCompletion(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request modelapi.ChatRequest,
) ([]byte, error) {
	// 1. 空客户端、空上下文和流式请求在任何转换或网络操作前拒绝。
	if c == nil || ctx == nil || request.Stream {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 2. 供应商无关请求经过确定性 GenerateContent 映射。
	nativeRequest, err := ConvertChatRequest(request)
	if err != nil {
		return nil, err
	}
	if nativeRequest.Stream {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 3. 原生请求交给单次 HTTP 调用，生成请求不会自动重试。
	return c.createGenerateContent(ctx, channel, nativeRequest)
}

// createGenerateContent 发送已转换的非流式请求并转换响应。
func (c *Client) createGenerateContent(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request GenerateContentRequest,
) ([]byte, error) {
	// 1. 只接受启用的 Gemini 渠道、合法凭据和完整非流式原生请求。
	if c == nil ||
		ctx == nil ||
		channel.Channel.Provider != provider.KindGemini ||
		channel.Channel.Status != provider.StatusActive ||
		request.Stream ||
		!validGeminiModelIdentifier(request.Model) ||
		len(request.Contents) == 0 {
		return nil, &Error{Kind: ErrInvalidRequest}
	}
	if channel.Credential == "" || !validGeminiHeaderValue(channel.Credential) {
		return nil, &Error{Kind: ErrAuthentication}
	}

	// 2. 使用 URL 结构追加模型端点，序列化失败不会发送网络请求。
	endpoint, err := geminiGenerateContentEndpoint(
		channel.Channel.BaseURL,
		request.Model,
		false,
	)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidRequest}
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidRequest}
	}
	upstreamRequest, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		endpoint,
		bytes.NewReader(requestBody),
	)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 3. 只设置 Gemini 协议所需的白名单请求头，API Key 永不进入 URL。
	upstreamRequest.Header.Set("x-goog-api-key", channel.Credential)
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "application/json")
	upstreamRequest.Header.Set("User-Agent", c.userAgent)

	// 4. 只发送一次请求，网络、取消和超时失败转换为稳定错误分类。
	response, err := c.httpClient.Do(upstreamRequest)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return nil, classifyGeminiRequestError(ctx, err)
	}
	if response == nil || response.Body == nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	defer response.Body.Close()

	// 5. 非成功状态只读取受限机器字段，绝不复制上游错误消息。
	if response.StatusCode != http.StatusOK {
		return nil, readGeminiUpstreamError(ctx, response)
	}

	// 6. 成功响应必须声明 JSON，并在固定上限内完整缓冲后再转换。
	mediaType, _, mediaTypeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaTypeErr != nil || mediaType != "application/json" {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	body, err := readGeminiLimited(response.Body, maxGenerateContentResponseBytes)
	if err != nil {
		return nil, classifyGeminiBodyReadError(ctx, err)
	}

	// 7. 原始 JSON 由转换器执行重复字段、结构和协议契约校验。
	converted, err := ConvertGenerateContentResponse(body, request.Model, c.now)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	return converted, nil
}

// geminiGenerateContentEndpoint 安全构造 Gemini 普通或流式模型端点。
func geminiGenerateContentEndpoint(
	baseURL string,
	model string,
	stream bool,
) (string, error) {
	// 1. 即使地址来自内部渠道，也在发送凭据前再次校验安全结构。
	parsed, err := url.Parse(baseURL)
	if err != nil ||
		parsed.Scheme != "https" ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" ||
		!validGeminiModelIdentifier(model) {
		return "", errors.New("invalid Gemini endpoint")
	}

	// 2. JoinPath 只追加已经通过白名单的模型标识和固定操作名称。
	operation := "generateContent"
	if stream {
		operation = "streamGenerateContent"
	}
	endpoint := parsed.JoinPath("models", model+":"+operation)

	// 3. 流式端点只允许固定 alt=sse 查询参数，认证信息始终留在请求头。
	if stream {
		query := endpoint.Query()
		query.Set("alt", "sse")
		endpoint.RawQuery = query.Encode()
	}
	return endpoint.String(), nil
}

// validGeminiModelIdentifier 判断模型标识是否满足进入 URL 路径的严格白名单。
func validGeminiModelIdentifier(model string) bool {
	// 1. 模型长度按原始字节计算，拒绝空值和超限值。
	if len(model) == 0 || len(model) > 128 {
		return false
	}

	// 2. 首字节只能是 ASCII 字母或数字。
	first := model[0]
	if !isGeminiASCIIAlphaNumeric(first) {
		return false
	}

	// 3. 后续字节只接受 ASCII 字母、数字、点、下划线和连字符。
	for index := 1; index < len(model); index++ {
		current := model[index]
		if !isGeminiASCIIAlphaNumeric(current) &&
			current != '.' &&
			current != '_' &&
			current != '-' {
			return false
		}
	}
	return true
}

// isGeminiASCIIAlphaNumeric 判断单字节是否为 ASCII 字母或数字。
func isGeminiASCIIAlphaNumeric(value byte) bool {
	// 1. 显式范围避免 Unicode 或区域设置改变路径白名单。
	return (value >= 'a' && value <= 'z') ||
		(value >= 'A' && value <= 'Z') ||
		(value >= '0' && value <= '9')
}

// readGeminiUpstreamError 把非成功状态转换为安全 Gemini 错误。
func readGeminiUpstreamError(ctx context.Context, response *http.Response) error {
	// 1. HTTP 状态码先决定稳定分类，分类过程不依赖响应正文。
	kind := classifyGeminiHTTPStatus(response.StatusCode)
	requestID := response.Header.Get("x-goog-request-id")
	if requestID == "" {
		requestID = response.Header.Get("x-request-id")
	}
	upstreamErr := &Error{
		Kind:       kind,
		StatusCode: response.StatusCode,
		RequestID:  safeDiagnosticToken(requestID, 128),
	}

	// 2. 错误正文解析失败不改变已经确定的 HTTP 分类。
	body, err := readGeminiLimited(response.Body, maxGeminiErrorResponseBytes)
	if err != nil {
		if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		if isGeminiTimeout(ctx, err) {
			upstreamErr.Kind = ErrTimeout
		}
		return upstreamErr
	}
	if err := validateJSONNoDuplicateFields(body); err != nil {
		return upstreamErr
	}
	var envelope googleErrorEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return upstreamErr
	}

	// 3. 只有完整通过白名单的 Google RPC 状态才允许细化分类与诊断。
	rpcStatus := safeDiagnosticToken(envelope.Error.Status, 64)
	if rpcStatus != "" {
		upstreamErr.RPCStatus = rpcStatus
		if rpcKind := classifyGeminiRPCStatus(rpcStatus); rpcKind != nil {
			upstreamErr.Kind = rpcKind
		}
	}
	return upstreamErr
}

// classifyGeminiHTTPStatus 把 HTTP 状态码映射为稳定错误分类。
func classifyGeminiHTTPStatus(statusCode int) error {
	// 1. 已知认证、超时、限流和服务端状态具有明确分类。
	switch {
	case statusCode == http.StatusUnauthorized ||
		statusCode == http.StatusForbidden:
		return ErrAuthentication
	case statusCode == http.StatusRequestTimeout ||
		statusCode == http.StatusGatewayTimeout:
		return ErrTimeout
	case statusCode == http.StatusTooManyRequests:
		return ErrRateLimited
	case statusCode >= 500:
		return ErrUnavailable
	case statusCode == http.StatusBadRequest ||
		statusCode == http.StatusNotFound ||
		statusCode == http.StatusUnprocessableEntity:
		return ErrInvalidRequest
	case statusCode >= 400:
		return ErrInvalidRequest
	default:
		return ErrInvalidResponse
	}
}

// classifyGeminiRPCStatus 把 Google RPC 状态映射为稳定错误分类。
func classifyGeminiRPCStatus(status string) error {
	// 1. 只识别设计约定的固定大写状态，未知值保留 HTTP 分类。
	switch status {
	case "INVALID_ARGUMENT":
		return ErrInvalidRequest
	case "UNAUTHENTICATED", "PERMISSION_DENIED":
		return ErrAuthentication
	case "DEADLINE_EXCEEDED":
		return ErrTimeout
	case "RESOURCE_EXHAUSTED":
		return ErrRateLimited
	case "INTERNAL", "UNAVAILABLE":
		return ErrUnavailable
	default:
		return nil
	}
}

// readGeminiLimited 读取最多 limit 字节并拒绝超限内容。
func readGeminiLimited(source io.Reader, limit int64) ([]byte, error) {
	// 1. 缺失来源或非正上限属于固定读取错误。
	if source == nil || limit <= 0 {
		return nil, errGeminiResponseTooLarge
	}

	// 2. 多读取一个字节用于区分恰好达到上限和已经超限。
	body, err := io.ReadAll(io.LimitReader(source, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errGeminiResponseTooLarge
	}
	return body, nil
}

// classifyGeminiRequestError 分类请求发送阶段的网络、超时和取消错误。
func classifyGeminiRequestError(ctx context.Context, err error) error {
	// 1. 调用方主动取消原样返回，避免把下游断开伪装成上游故障。
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}

	// 2. 上下文截止或网络超时统一映射为稳定超时分类。
	if isGeminiTimeout(ctx, err) {
		return &Error{Kind: ErrTimeout}
	}
	return &Error{Kind: ErrUnavailable}
}

// classifyGeminiBodyReadError 分类已经收到成功响应头后的正文读取失败。
func classifyGeminiBodyReadError(ctx context.Context, err error) error {
	// 1. 调用方取消原样返回，避免把下游断开伪装成上游读取故障。
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}

	// 2. 超限属于协议错误，超时和其他读取故障分别归类。
	switch {
	case errors.Is(err, errGeminiResponseTooLarge):
		return &Error{Kind: ErrInvalidResponse}
	case isGeminiTimeout(ctx, err):
		return &Error{Kind: ErrTimeout}
	default:
		return &Error{Kind: ErrUnavailable}
	}
}

// isGeminiTimeout 判断失败是否由上下文或网络超时导致。
func isGeminiTimeout(ctx context.Context, err error) bool {
	// 1. 上下文截止时间和实现 net.Error 的超时都映射为同一分类。
	if (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

// validGeminiHeaderValue 判断请求头值是否只包含可打印 ASCII。
func validGeminiHeaderValue(value string) bool {
	// 1. 控制字符和非 ASCII 字节会导致请求头不稳定，因此发送前拒绝。
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character > 0x7e {
			return false
		}
	}
	return true
}
