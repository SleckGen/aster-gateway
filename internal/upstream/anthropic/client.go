package anthropic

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

// Anthropic Messages HTTP 协议常量集中描述固定版本和资源边界。
const (
	// APIVersion 是所有 Messages 请求使用的固定稳定 API 版本。
	APIVersion = "2023-06-01"
	// maxMessageResponseBytes 是非流式成功响应允许的最大字节数。
	maxMessageResponseBytes int64 = 16 << 20
	// maxErrorResponseBytes 是错误响应诊断解析允许的最大字节数。
	maxErrorResponseBytes int64 = 64 << 10
)

// errResponseTooLarge 表示上游正文超过当前操作允许的硬上限。
var errResponseTooLarge = errors.New("upstream response exceeds limit")

// httpDoer 抽象包内测试发送单个 Anthropic HTTP 请求所需的最小能力。
type httpDoer interface {
	// Do 发送请求并返回响应；实现必须遵守请求 Context。
	Do(*http.Request) (*http.Response, error)
}

// Client 调用 Anthropic Messages API 并输出 OpenAI 兼容结果。
type Client struct {
	// httpClient 是带总超时和重定向策略的请求执行器。
	httpClient httpDoer
	// userAgent 标识当前网关版本但不包含渠道或凭据信息。
	userAgent string
	// now 提供响应创建时间，测试可以注入固定时钟。
	now func() time.Time
}

// ClientOptions 描述 Anthropic 非流式客户端的显式依赖。
type ClientOptions struct {
	// HTTPClient 提供传输和总超时；构造器会复制并覆盖重定向策略。
	HTTPClient *http.Client
	// UserAgent 标识当前网关版本。
	UserAgent string
	// Now 提供当前时间；空值使用 time.Now。
	Now func() time.Time
}

// upstreamErrorEnvelope 只接收允许用于安全错误分类的字段。
type upstreamErrorEnvelope struct {
	// Type 必须为 error。
	Type string `json:"type"`
	// Error 保存机器可读类型；Message 只用于完成解码且绝不返回或记录。
	Error struct {
		// Type 是上游机器可读错误类型。
		Type string `json:"type"`
		// Message 是禁止进入网关错误和日志的上游文本。
		Message string `json:"message"`
	} `json:"error"`
}

// NewHTTPClient 创建带总超时且拒绝重定向的生产上游客户端。
func NewHTTPClient(timeout time.Duration) *http.Client {
	// 1. ErrUseLastResponse 保留首个重定向响应，并阻止 API Key 被发送到目标地址。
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

// NewClient 使用默认时钟创建强制拒绝重定向的 Anthropic 非流式客户端。
func NewClient(httpClient *http.Client, userAgent string) (*Client, error) {
	// 1. 简化构造器委托完整选项构造器，避免两套校验规则。
	return NewClientWithOptions(ClientOptions{
		HTTPClient: httpClient,
		UserAgent:  userAgent,
		Now:        time.Now,
	})
}

// NewClientWithOptions 校验依赖并创建 Anthropic 非流式客户端。
func NewClientWithOptions(options ClientOptions) (*Client, error) {
	// 1. 标准 HTTP 客户端必须在服务启动阶段完整注入。
	if options.HTTPClient == nil {
		return nil, errors.New("Anthropic HTTP client must not be nil")
	}

	// 2. User-Agent 必须是可安全写入 HTTP 头的非空可打印 ASCII。
	userAgent := strings.TrimSpace(options.UserAgent)
	if userAgent == "" || !validHeaderValue(userAgent) {
		return nil, errors.New("Anthropic User-Agent must be a printable ASCII value")
	}

	// 3. 复制调用方客户端并强制拒绝所有重定向，防止 x-api-key 被转发到其他地址。
	httpClient := *options.HTTPClient
	httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	// 4. 空时钟使用标准实现，显式时钟则原样保存供确定性测试使用。
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return newClientWithDoer(&httpClient, userAgent, now)
}

// newClientWithDoer 创建允许包内测试注入最小执行器的非流式客户端。
func newClientWithDoer(
	httpClient httpDoer,
	userAgent string,
	now func() time.Time,
) (*Client, error) {
	// 1. 私有构造边界仍校验执行器，避免异常测试依赖产生空指针。
	if httpClient == nil {
		return nil, errors.New("Anthropic HTTP client must not be nil")
	}

	// 2. 私有入口沿用公共构造器的 User-Agent 约束。
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" || !validHeaderValue(userAgent) {
		return nil, errors.New("Anthropic User-Agent must be a printable ASCII value")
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

// CreateChatCompletion 转换规范化请求并执行一次非流式 Anthropic 调用。
func (c *Client) CreateChatCompletion(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request modelapi.ChatRequest,
) ([]byte, error) {
	// 1. 供应商无关请求先经过确定性 Messages 映射。
	nativeRequest, err := ConvertChatRequest(request)
	if err != nil {
		return nil, err
	}
	if nativeRequest.Stream {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 2. 原生请求交给单次 HTTP 调用，生成请求不会自动重试。
	return c.createMessageCompletion(ctx, channel, nativeRequest)
}

// createMessageCompletion 发送已转换的非流式请求并转换响应。
func (c *Client) createMessageCompletion(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request MessagesRequest,
) ([]byte, error) {
	// 1. 只接受启用的 Anthropic 渠道、非空凭据和非流式原生请求。
	if channel.Channel.Provider != provider.KindAnthropic ||
		channel.Channel.Status != provider.StatusActive {
		return nil, &Error{Kind: ErrInvalidRequest}
	}
	if channel.Credential == "" {
		return nil, &Error{Kind: ErrAuthentication}
	}
	if request.Stream || strings.TrimSpace(request.Model) == "" ||
		request.MaxTokens <= 0 || len(request.Messages) == 0 {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 2. 使用 URL 结构追加固定路径，序列化失败不会发送任何上游请求。
	endpoint, err := messagesEndpoint(channel.Channel.BaseURL)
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

	// 3. 仅设置 Anthropic 协议所需的白名单请求头。
	upstreamRequest.Header.Set("x-api-key", channel.Credential)
	upstreamRequest.Header.Set("anthropic-version", APIVersion)
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "application/json")
	upstreamRequest.Header.Set("User-Agent", c.userAgent)

	// 4. 只发送一次请求，网络与超时失败转换为稳定错误分类。
	response, err := c.httpClient.Do(upstreamRequest)
	if err != nil {
		return nil, classifyRequestError(ctx, err)
	}
	if contextErr := requestContextError(ctx); contextErr != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return nil, contextErr
	}
	if response == nil || response.Body == nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	defer response.Body.Close()

	// 5. 非成功状态只读取受限机器字段，绝不复制上游错误消息。
	if response.StatusCode != http.StatusOK {
		return nil, readUpstreamError(ctx, response)
	}

	// 6. 成功响应必须声明 JSON，并在固定上限内完整缓冲后再转换。
	mediaType, _, mediaTypeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaTypeErr != nil || mediaType != "application/json" {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	body, err := readLimited(response.Body, maxMessageResponseBytes)
	if err != nil {
		return nil, classifyBodyReadError(ctx, err)
	}
	if contextErr := requestContextError(ctx); contextErr != nil {
		return nil, contextErr
	}

	// 7. 只接受单个 JSON 对象，随后由转换器完成完整响应契约校验。
	var message MessageResponse
	if err := decodeSingleJSON(body, &message); err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	converted, err := ConvertMessageResponse(message, c.now)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	return converted, nil
}

// messagesEndpoint 使用安全 URL 结构向版本根地址追加 Messages 路径。
func messagesEndpoint(baseURL string) (string, error) {
	// 1. 即使地址来自内部渠道，也在发送凭据前再次校验安全结构。
	parsed, err := url.Parse(baseURL)
	if err != nil ||
		parsed.Scheme != "https" ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", errors.New("invalid Anthropic base URL")
	}

	// 2. JoinPath 在路径层追加固定相对路径，避免字符串拼接改变地址语义。
	return parsed.JoinPath("messages").String(), nil
}

// readUpstreamError 把非成功状态转换为安全 Anthropic 错误。
func readUpstreamError(ctx context.Context, response *http.Response) error {
	// 1. 状态码先决定稳定分类，分类过程不依赖响应正文。
	kind := ErrInvalidRequest
	switch {
	case response.StatusCode == http.StatusUnauthorized ||
		response.StatusCode == http.StatusForbidden:
		kind = ErrAuthentication
	case response.StatusCode == http.StatusTooManyRequests:
		kind = ErrRateLimited
	case response.StatusCode == 529:
		kind = ErrOverloaded
	case response.StatusCode == http.StatusRequestTimeout:
		kind = ErrTimeout
	case response.StatusCode >= 500:
		kind = ErrUnavailable
	case response.StatusCode < 400:
		kind = ErrInvalidResponse
	}

	// 2. 请求标识必须经过字符和长度约束才允许进入安全错误。
	requestID := response.Header.Get("request-id")
	if requestID == "" {
		requestID = response.Header.Get("x-request-id")
	}
	upstreamErr := &Error{
		Kind:       kind,
		StatusCode: response.StatusCode,
		RequestID:  safeDiagnosticToken(requestID, 128),
	}

	// 3. 错误正文解析失败不改变已经确定的状态分类。
	body, err := readLimited(response.Body, maxErrorResponseBytes)
	if err != nil {
		if isTimeout(ctx, err) {
			upstreamErr.Kind = ErrTimeout
		}
		return upstreamErr
	}
	var envelope upstreamErrorEnvelope
	if err := decodeSingleJSON(body, &envelope); err == nil && envelope.Type == "error" {
		upstreamErr.Type = safeDiagnosticToken(envelope.Error.Type, 64)
	}
	return upstreamErr
}

// readLimited 读取最多 limit 字节并拒绝超限内容。
func readLimited(source io.Reader, limit int64) ([]byte, error) {
	// 1. 多读取一个字节用于区分恰好达到上限和已经超限。
	body, err := io.ReadAll(io.LimitReader(source, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errResponseTooLarge
	}
	return body, nil
}

// decodeSingleJSON 解码一个 JSON 值并拒绝尾随内容。
func decodeSingleJSON(body []byte, destination any) error {
	// 1. 在结构体解码前拒绝任意层级重复键和尾随内容。
	if err := validateJSONNoDuplicateFields(body); err != nil {
		return err
	}

	// 2. 解码主值；具体结构和未知字段策略由调用方验证。
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(destination); err != nil {
		return err
	}

	// 3. 第二次解码仍要求 EOF，保持调用方无法绕过单值契约。
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON")
		}
		return err
	}
	return nil
}

// classifyRequestError 分类请求发送阶段的网络、超时和取消错误。
func classifyRequestError(ctx context.Context, err error) error {
	// 1. 父上下文状态优先，避免把下游断开伪装成上游故障。
	if contextErr := requestContextError(ctx); contextErr != nil {
		return contextErr
	}

	// 2. 上下文截止或网络超时统一映射为稳定超时分类。
	if isTimeout(ctx, err) {
		return &Error{Kind: ErrTimeout}
	}
	return &Error{Kind: ErrUnavailable}
}

// classifyBodyReadError 分类已经收到成功响应头后的正文读取失败。
func classifyBodyReadError(ctx context.Context, err error) error {
	// 1. 父上下文取消或截止优先于底层正文读取错误。
	if contextErr := requestContextError(ctx); contextErr != nil {
		return contextErr
	}
	// 2. 超限属于协议错误，超时和其他读取故障分别归类。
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
	// 1. 调用方主动取消原样返回，使上层可以静默结束请求。
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	// 2. 调用方截止仍映射为稳定的上游超时分类。
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &Error{Kind: ErrTimeout}
	}
	return nil
}

// isTimeout 判断失败是否由上下文或网络超时导致。
func isTimeout(ctx context.Context, err error) bool {
	// 1. 上下文截止时间和实现 net.Error 的超时都映射为同一分类。
	if errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

// validHeaderValue 判断请求头值是否只包含可打印 ASCII。
func validHeaderValue(value string) bool {
	// 1. 控制字符和非 ASCII 字节会导致请求头不稳定，因此构造时拒绝。
	for _, character := range value {
		if character < 0x20 || character > 0x7e {
			return false
		}
	}
	return true
}
