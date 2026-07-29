package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"aster-gateway/internal/modelapi"
	"aster-gateway/internal/provider"
)

// Anthropic 流式传输边界限制事件内存和默认连接生命周期。
const (
	// anthropicStreamReaderBytes 是 SSE 行读取器的初始缓冲区大小。
	anthropicStreamReaderBytes = 32 << 10
	// maxAnthropicStreamEventBytes 是单个完整 Anthropic SSE 事件允许的最大字节数。
	maxAnthropicStreamEventBytes = 2 << 20
	// defaultAnthropicStreamOpenTimeout 是简化构造器使用的连接打开时限。
	defaultAnthropicStreamOpenTimeout = 15 * time.Second
	// defaultAnthropicStreamIdleTimeout 是简化构造器使用的事件空闲时限。
	defaultAnthropicStreamIdleTimeout = time.Minute
	// defaultAnthropicStreamMaxDuration 是简化构造器使用的单次流最大时长。
	defaultAnthropicStreamMaxDuration = 10 * time.Minute
)

// Anthropic 流式传输内部错误只描述固定阶段，不包含请求或事件内容。
var (
	// errAnthropicStreamOpenTimeout 表示连接、上传或响应头等待超过打开时限。
	errAnthropicStreamOpenTimeout = errors.New("Anthropic stream open timeout")
	// errAnthropicStreamIdleTimeout 表示等待下一个完整 SSE 事件超过空闲时限。
	errAnthropicStreamIdleTimeout = errors.New("Anthropic stream idle timeout")
	// errAnthropicStreamMaxDuration 表示流的完整生命周期超过最大时长。
	errAnthropicStreamMaxDuration = errors.New("Anthropic stream maximum duration exceeded")
	// errAnthropicStreamEventTooLarge 表示单个完整 SSE 事件超过内存硬上限。
	errAnthropicStreamEventTooLarge = errors.New("Anthropic stream event exceeds limit")
	// errAnthropicStreamFrameIncomplete 表示 SSE 事件未由空行完整结束。
	errAnthropicStreamFrameIncomplete = errors.New("Anthropic stream event is incomplete")
)

// StreamingClient 调用 Anthropic Messages SSE 接口并输出 OpenAI 兼容事件。
type StreamingClient struct {
	// httpClient 是禁用总超时、拒绝重定向且保留调用方 TLS 配置的独立客户端。
	httpClient *http.Client
	// userAgent 标识当前网关版本但不包含渠道或凭据信息。
	userAgent string
	// openTimeout 限制连接、请求上传和响应头返回的完整打开阶段。
	openTimeout time.Duration
	// idleTimeout 限制等待下一个完整 Anthropic SSE 事件的时长。
	idleTimeout time.Duration
	// maxDuration 限制单次流式请求的完整生命周期。
	maxDuration time.Duration
	// now 提供 OpenAI 流式 created 字段，测试可以注入固定时钟。
	now func() time.Time
}

// StreamingClientOptions 描述 Anthropic 流式客户端的传输和生命周期边界。
type StreamingClientOptions struct {
	// HTTPClient 提供 TLS Transport；构造器会复制并覆盖重定向与总超时策略。
	HTTPClient *http.Client
	// UserAgent 标识当前网关版本。
	UserAgent string
	// OpenTimeout 限制获得上游响应头前的完整打开阶段。
	OpenTimeout time.Duration
	// IdleTimeout 限制两个完整 SSE 事件之间的等待时间。
	IdleTimeout time.Duration
	// MaxDuration 限制单次 SSE 流的最大存活时间。
	MaxDuration time.Duration
	// Now 提供当前时间；空值使用 time.Now。
	Now func() time.Time
}

// anthropicSSEEvent 保存一个完成分帧但尚未转换的 Anthropic 事件。
type anthropicSSEEvent struct {
	// name 是 SSE event 字段的最终值。
	name string
	// data 是按照 SSE 规则用换行拼接后的 data 字段。
	data []byte
	// skip 表示事件只包含注释或控制字段，不进入协议转换器。
	skip bool
}

// messageStreamResult 是后台读取器向 Next 交付的一组转换结果。
type messageStreamResult struct {
	// events 保存一个 Anthropic 输入事件生成的零个或多个 OpenAI 事件。
	events []StreamEvent
}

// MessageStream 管理单次 Anthropic SSE 响应的读取、转换、超时和取消。
type MessageStream struct {
	// body 是当前流独占的上游响应正文。
	body io.ReadCloser
	// reader 按 SSE 行边界读取上游正文。
	reader *bufio.Reader
	// converter 串行校验 Anthropic 事件并生成 OpenAI 事件。
	converter *StreamConverter
	// ctx 继承下游取消并携带内部超时原因。
	ctx context.Context
	// cancel 以固定原因终止当前流。
	cancel context.CancelCauseFunc
	// maxTimer 在完整流达到最大时长时取消上下文。
	maxTimer *time.Timer
	// idleTimeout 限制一次实际正文读取等待的时间。
	idleTimeout time.Duration
	// results 使用无缓冲交付，对后台转换施加有界背压。
	results chan messageStreamResult
	// nextMu 串行化 Next，并保护 pending 的交付顺序。
	nextMu sync.Mutex
	// pending 保存同一 Anthropic 输入事件生成但尚未交付的额外 OpenAI 事件。
	pending []StreamEvent
	// stateMu 保护读取协程和调用协程共享的终止状态。
	stateMu sync.Mutex
	// completed 表示已经正常处理 message_stop。
	completed bool
	// finalErr 保存流的稳定终止错误；正常完成时为空。
	finalErr error
	// closeOnce 保证上下文和响应正文只关闭一次。
	closeOnce sync.Once
	// closeErr 保存首次关闭响应正文的结果。
	closeErr error
}

// NewStreamingClient 使用安全默认时限创建 Anthropic 流式客户端。
func NewStreamingClient(httpClient *http.Client, userAgent string) (*StreamingClient, error) {
	// 1. 简化构造器委托完整选项构造器，避免维护两套传输校验。
	return NewStreamingClientWithOptions(StreamingClientOptions{
		HTTPClient:  httpClient,
		UserAgent:   userAgent,
		OpenTimeout: defaultAnthropicStreamOpenTimeout,
		IdleTimeout: defaultAnthropicStreamIdleTimeout,
		MaxDuration: defaultAnthropicStreamMaxDuration,
		Now:         time.Now,
	})
}

// NewStreamingClientWithOptions 校验依赖并创建独立 Anthropic 流式客户端。
func NewStreamingClientWithOptions(options StreamingClientOptions) (*StreamingClient, error) {
	// 1. 流式传输必须使用可复制的标准 HTTP 客户端，以便强制安全策略。
	if options.HTTPClient == nil {
		return nil, errors.New("Anthropic streaming HTTP client must not be nil")
	}

	// 2. User-Agent 必须是非空可打印 ASCII，不能把控制字符写入请求头。
	userAgent := strings.TrimSpace(options.UserAgent)
	if userAgent == "" || !validHeaderValue(userAgent) {
		return nil, errors.New("Anthropic streaming User-Agent must be a printable ASCII value")
	}

	// 3. 所有时限必须为正，最大时长必须覆盖打开和事件空闲阶段。
	if options.OpenTimeout <= 0 ||
		options.IdleTimeout <= 0 ||
		options.MaxDuration <= 0 ||
		options.MaxDuration < options.OpenTimeout ||
		options.MaxDuration < options.IdleTimeout {
		return nil, errors.New("Anthropic streaming timeouts are invalid")
	}

	// 4. 复制调用方 TLS Transport，但禁用隐藏总超时、Cookie 和自动重定向。
	httpClient := *options.HTTPClient
	httpClient.Timeout = 0
	httpClient.Jar = nil
	httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	// 5. 空时钟使用标准实现，显式时钟原样保留供确定性转换测试使用。
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &StreamingClient{
		httpClient:  &httpClient,
		userAgent:   userAgent,
		openTimeout: options.OpenTimeout,
		idleTimeout: options.IdleTimeout,
		maxDuration: options.MaxDuration,
		now:         now,
	}, nil
}

// CreateChatCompletionStream 转换规范化请求并打开一次 Anthropic Messages SSE 流。
func (c *StreamingClient) CreateChatCompletionStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request modelapi.ChatRequest,
) (*MessageStream, error) {
	// 1. 公开流入口只接受明确请求 SSE 的规范化聊天请求。
	if c == nil || ctx == nil || !request.Stream {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 2. 复用统一转换器生成原生 Messages 请求，转换错误保留稳定字段契约。
	nativeRequest, err := ConvertChatRequest(request)
	if err != nil {
		return nil, err
	}
	if !nativeRequest.Stream {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 3. include_usage 只交给下游流转换器，不进入 Anthropic 请求正文。
	return c.openMessageStream(ctx, channel, nativeRequest, request.IncludeUsage)
}

// openMessageStream 校验原生请求并取得 Anthropic SSE 响应正文所有权。
func (c *StreamingClient) openMessageStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request MessagesRequest,
	includeUsage bool,
) (*MessageStream, error) {
	// 1. 只接受启用的 Anthropic 渠道、非空凭据和完整流式 Messages 请求。
	if channel.Channel.Provider != provider.KindAnthropic ||
		channel.Channel.Status != provider.StatusActive ||
		!request.Stream ||
		strings.TrimSpace(request.Model) == "" ||
		request.MaxTokens <= 0 ||
		len(request.Messages) == 0 {
		return nil, &Error{Kind: ErrInvalidRequest}
	}
	if channel.Credential == "" {
		return nil, &Error{Kind: ErrAuthentication}
	}

	// 2. 使用安全 URL 结构追加固定路径，并只序列化一次原生请求。
	endpoint, err := messagesEndpoint(channel.Channel.BaseURL)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidRequest}
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 3. 单一带原因上下文同时承载下游取消、打开、空闲和最大时长终止。
	streamContext, cancel := context.WithCancelCause(ctx)
	maxTimer := time.AfterFunc(c.maxDuration, func() {
		cancel(errAnthropicStreamMaxDuration)
	})
	upstreamRequest, err := http.NewRequestWithContext(
		streamContext,
		http.MethodPost,
		endpoint,
		bytes.NewReader(requestBody),
	)
	if err != nil {
		maxTimer.Stop()
		cancel(context.Canceled)
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 4. 只设置 Anthropic 流式协议白名单头，并禁用自动压缩以保持事件边界。
	upstreamRequest.Header.Set("x-api-key", channel.Credential)
	upstreamRequest.Header.Set("anthropic-version", APIVersion)
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "text/event-stream")
	upstreamRequest.Header.Set("Accept-Encoding", "identity")
	upstreamRequest.Header.Set("User-Agent", c.userAgent)

	// 5. 打开计时器覆盖连接、请求上传和响应头等待；请求只发送一次且不重试。
	openTimerDone := make(chan struct{})
	openTimer := time.AfterFunc(c.openTimeout, func() {
		cancel(errAnthropicStreamOpenTimeout)
		close(openTimerDone)
	})
	response, err := c.httpClient.Do(upstreamRequest)
	if !openTimer.Stop() {
		<-openTimerDone
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		maxTimer.Stop()
		return nil, classifyMessageStreamContext(streamContext)
	}
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		maxTimer.Stop()
		classifiedErr := classifyMessageStreamRequestError(ctx, streamContext, err)
		cancel(classifiedErr)
		return nil, classifiedErr
	}
	if response == nil || response.Body == nil {
		maxTimer.Stop()
		cancel(context.Canceled)
		return nil, &Error{Kind: ErrInvalidResponse}
	}

	// 6. 非成功状态在错误正文大小和读取时限内完成安全分类。
	if response.StatusCode != http.StatusOK {
		return nil, c.readMessageStreamUpstreamError(
			streamContext,
			cancel,
			maxTimer,
			response,
		)
	}

	// 7. 成功响应必须明确声明 SSE，其他媒体类型在交付下游前拒绝。
	mediaType, _, mediaTypeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaTypeErr != nil || mediaType != "text/event-stream" {
		_ = response.Body.Close()
		maxTimer.Stop()
		cancel(context.Canceled)
		return nil, &Error{Kind: ErrInvalidResponse}
	}

	// 8. 流对象取得正文所有权，并立即启动单一后台读取转换协程。
	stream := &MessageStream{
		body:        response.Body,
		reader:      bufio.NewReaderSize(response.Body, anthropicStreamReaderBytes),
		converter:   NewStreamConverter(includeUsage, c.now),
		ctx:         streamContext,
		cancel:      cancel,
		maxTimer:    maxTimer,
		idleTimeout: c.idleTimeout,
		results:     make(chan messageStreamResult),
	}
	go stream.readEvents()
	return stream, nil
}

// readMessageStreamUpstreamError 在固定大小和事件空闲时限内分类非成功响应。
func (c *StreamingClient) readMessageStreamUpstreamError(
	streamContext context.Context,
	cancel context.CancelCauseFunc,
	maxTimer *time.Timer,
	response *http.Response,
) error {
	// 1. 错误正文读取放入容量一通道，使取消和计时分支不会遗留发送协程。
	result := make(chan error, 1)
	go func() {
		result <- readUpstreamError(streamContext, response)
	}()
	errorBodyTimer := time.NewTimer(c.idleTimeout)
	defer errorBodyTimer.Stop()

	// 2. 任一分支都停止最大时长计时并关闭响应正文。
	finish := func(cause error) {
		maxTimer.Stop()
		cancel(cause)
		_ = response.Body.Close()
	}
	select {
	case upstreamErr := <-result:
		if streamContext.Err() != nil {
			contextErr := classifyMessageStreamContext(streamContext)
			finish(contextErr)
			return contextErr
		}
		sanitizedErr := sanitizeStreamingUpstreamError(upstreamErr)
		finish(sanitizedErr)
		return sanitizedErr
	case <-streamContext.Done():
		contextErr := classifyMessageStreamContext(streamContext)
		finish(contextErr)
		return contextErr
	case <-errorBodyTimer.C:
		timeoutErr := &Error{Kind: ErrTimeout}
		finish(errAnthropicStreamIdleTimeout)
		return timeoutErr
	}
}

// Next 返回下一个完整 OpenAI SSE 事件，并展开单个 Anthropic 事件产生的多个输出。
func (s *MessageStream) Next() (StreamEvent, error) {
	// 1. 串行化调用，保证 pending、错误和终止标记严格按转换顺序交付。
	s.nextMu.Lock()
	defer s.nextMu.Unlock()

	// 2. 优先交付已转换的额外输出，例如最终用量块后的 `[DONE]`。
	if len(s.pending) > 0 {
		event := s.pending[0]
		s.pending = s.pending[1:]
		return event, nil
	}
	if completed, finalErr := s.state(); completed {
		return StreamEvent{}, io.EOF
	} else if finalErr != nil {
		return StreamEvent{}, finalErr
	}

	// 3. 等待后台结果；上下文结束时返回对应的取消或超时分类。
	for {
		select {
		case result, ok := <-s.results:
			if !ok {
				completed, finalErr := s.state()
				if completed {
					return StreamEvent{}, io.EOF
				}
				if finalErr != nil {
					return StreamEvent{}, finalErr
				}
				return StreamEvent{}, classifyMessageStreamContext(s.ctx)
			}
			if len(result.events) == 0 {
				continue
			}
			event := result.events[0]
			s.pending = append(s.pending[:0], result.events[1:]...)
			return event, nil
		case <-s.ctx.Done():
			completed, finalErr := s.state()
			if completed && len(s.pending) == 0 {
				return StreamEvent{}, io.EOF
			}
			if finalErr != nil {
				return StreamEvent{}, finalErr
			}
			return StreamEvent{}, classifyMessageStreamContext(s.ctx)
		}
	}
}

// Close 幂等取消上游请求并关闭响应正文。
func (s *MessageStream) Close() error {
	// 1. 调用方关闭使用标准取消原因；正常完成和内部错误由已有状态优先返回。
	return s.closeWithCause(context.Canceled)
}

// readEvents 串行分帧、严格校验并转换 Anthropic SSE 事件。
func (s *MessageStream) readEvents() {
	// 1. 只有读取协程关闭结果通道，避免取消与正常终止发生双重关闭。
	defer close(s.results)
	for {
		// 2. 每次实际正文读取都使用独立空闲计时，交付背压期间不计算上游空闲。
		event, err := s.readEventWithIdleTimeout()
		if err != nil {
			s.finish(false, s.classifyReadError(err))
			return
		}
		if event.skip {
			continue
		}

		// 3. 每个 data 负载先执行严格单值、重复键和深度校验，再进入状态转换器。
		if err := validateJSONNoDuplicateFields(event.data); err != nil {
			s.finish(false, &Error{Kind: ErrInvalidResponse})
			return
		}
		converted, err := s.converter.Convert(event.name, event.data)
		if err != nil {
			s.finish(false, err)
			return
		}
		if len(converted) == 0 {
			continue
		}

		// 4. 无缓冲交付保证最多保留一组已转换输出，并允许取消解除发送阻塞。
		terminal := streamEventsContainDone(converted)
		select {
		case s.results <- messageStreamResult{events: converted}:
		case <-s.ctx.Done():
			s.finish(false, classifyMessageStreamContext(s.ctx))
			return
		}
		if !terminal {
			continue
		}

		// 5. message_stop 必须通过转换器最终校验，随后立即结束上游流。
		if err := s.converter.Finish(); err != nil {
			s.finish(false, err)
			return
		}
		s.finish(true, nil)
		return
	}
}

// readEventWithIdleTimeout 在单次正文读取周围施加事件空闲时限。
func (s *MessageStream) readEventWithIdleTimeout() (anthropicSSEEvent, error) {
	// 1. 计时回调使用固定原因取消请求，使阻塞的网络读取立即返回。
	timerDone := make(chan struct{})
	idleTimer := time.AfterFunc(s.idleTimeout, func() {
		s.cancel(errAnthropicStreamIdleTimeout)
		close(timerDone)
	})
	event, err := readAnthropicSSEEvent(s.reader, maxAnthropicStreamEventBytes)

	// 2. 到期回调若已经开始，等待原因写入完成并以超时优先于竞争事件。
	if !idleTimer.Stop() {
		<-timerDone
		return anthropicSSEEvent{}, classifyMessageStreamContext(s.ctx)
	}
	return event, err
}

// finish 保存终止状态并释放当前流拥有的全部传输资源。
func (s *MessageStream) finish(completed bool, err error) {
	// 1. 状态先于通道关闭发布，Next 在观察关闭后可以取得稳定结果。
	s.stateMu.Lock()
	if completed {
		s.completed = true
		s.finalErr = nil
	} else if s.finalErr == nil {
		s.finalErr = err
	}
	s.stateMu.Unlock()

	// 2. 正常终止和错误终止都立即停止计时并关闭上游正文。
	cause := err
	if cause == nil {
		cause = context.Canceled
	}
	_ = s.closeWithCause(cause)
}

// state 返回当前终止状态的同步快照。
func (s *MessageStream) state() (bool, error) {
	// 1. 使用互斥读取，避免 Next 与后台读取协程发生数据竞态。
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.completed, s.finalErr
}

// closeWithCause 使用指定原因幂等终止上下文并关闭响应正文。
func (s *MessageStream) closeWithCause(cause error) error {
	// 1. 首次关闭停止最大时长计时，并以固定原因唤醒所有网络操作。
	s.closeOnce.Do(func() {
		if s.maxTimer != nil {
			s.maxTimer.Stop()
		}
		s.cancel(cause)
		s.closeErr = s.body.Close()
	})
	return s.closeErr
}

// classifyReadError 把流正文读取结果转换为稳定公共分类。
func (s *MessageStream) classifyReadError(err error) error {
	// 1. 上下文原因优先，避免把空闲、最大时长或下游取消误报为协议错误。
	if s.ctx.Err() != nil {
		return classifyMessageStreamContext(s.ctx)
	}

	// 2. 干净 EOF 交给转换器判断是否缺少 message_stop。
	if errors.Is(err, io.EOF) {
		return s.converter.Finish()
	}

	// 3. 分帧、大小和严格 JSON 问题属于无效响应，其他读取故障属于不可用。
	switch {
	case errors.Is(err, errAnthropicStreamEventTooLarge),
		errors.Is(err, errAnthropicStreamFrameIncomplete):
		return &Error{Kind: ErrInvalidResponse}
	case isTimeout(s.ctx, err):
		return &Error{Kind: ErrTimeout}
	default:
		return &Error{Kind: ErrUnavailable}
	}
}

// classifyMessageStreamRequestError 分类打开流阶段的网络、取消和超时错误。
func classifyMessageStreamRequestError(
	parentContext context.Context,
	streamContext context.Context,
	err error,
) error {
	// 1. 调用方主动取消必须原样返回，HTTP 层可以静默结束下游连接。
	if errors.Is(parentContext.Err(), context.Canceled) {
		return context.Canceled
	}

	// 2. 调用方截止、内部时限和网络超时统一映射为稳定超时。
	if errors.Is(parentContext.Err(), context.DeadlineExceeded) ||
		errors.Is(context.Cause(streamContext), errAnthropicStreamOpenTimeout) ||
		errors.Is(context.Cause(streamContext), errAnthropicStreamMaxDuration) ||
		isTimeout(streamContext, err) {
		return &Error{Kind: ErrTimeout}
	}
	return &Error{Kind: ErrUnavailable}
}

// classifyMessageStreamContext 把带原因上下文转换为稳定流终止分类。
func classifyMessageStreamContext(ctx context.Context) error {
	// 1. 所有内部时限和调用方截止统一为上游超时。
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, errAnthropicStreamOpenTimeout),
		errors.Is(cause, errAnthropicStreamIdleTimeout),
		errors.Is(cause, errAnthropicStreamMaxDuration),
		errors.Is(cause, context.DeadlineExceeded):
		return &Error{Kind: ErrTimeout}
	case errors.Is(cause, context.Canceled):
		return context.Canceled
	case cause != nil:
		return &Error{Kind: ErrUnavailable}
	default:
		return &Error{Kind: ErrUnavailable}
	}
}

// sanitizeStreamingUpstreamError 复制并限制错误中的上游诊断标识。
func sanitizeStreamingUpstreamError(err error) error {
	// 1. 非 Anthropic 结构错误直接保持现有稳定分类。
	var upstreamErr *Error
	if !errors.As(err, &upstreamErr) || upstreamErr == nil {
		return err
	}

	// 2. 复制值后清理请求标识和错误类型，绝不保存原始诊断字符串。
	sanitized := *upstreamErr
	sanitized.RequestID = safeDiagnosticToken(upstreamErr.RequestID, 128)
	sanitized.Type = safeDiagnosticToken(upstreamErr.Type, 64)
	return &sanitized
}

// streamEventsContainDone 判断一组转换结果是否包含唯一终止标记。
func streamEventsContainDone(events []StreamEvent) bool {
	// 1. 转换器只会在 message_stop 的最后一个输出上设置 Done。
	for _, event := range events {
		if event.Done {
			return true
		}
	}
	return false
}

// readAnthropicSSEEvent 按固定上限读取一个完整 Anthropic SSE 事件。
func readAnthropicSSEEvent(
	reader *bufio.Reader,
	maxEventBytes int,
) (anthropicSSEEvent, error) {
	// 1. 缺失读取器或非正上限属于本地协议配置错误。
	if reader == nil || maxEventBytes <= 0 {
		return anthropicSSEEvent{}, errAnthropicStreamFrameIncomplete
	}

	// 2. 外层循环跳过不携带字段的纯空事件。
	for {
		totalBytes := 0
		hasFields := false
		hasComment := false
		eventName := ""
		dataLines := make([][]byte, 0, 1)

		for {
			// 3. 按事件剩余容量读取完整一行，禁止超长单行或多行累计超限。
			line, err := readAnthropicSSELine(reader, maxEventBytes-totalBytes)
			if err != nil {
				if errors.Is(err, io.EOF) {
					if len(line) == 0 && !hasFields && !hasComment {
						return anthropicSSEEvent{}, io.EOF
					}
					return anthropicSSEEvent{}, errAnthropicStreamFrameIncomplete
				}
				return anthropicSSEEvent{}, err
			}
			totalBytes += len(line)
			lineContent := trimAnthropicSSELineEnding(line)

			// 4. 空行结束当前事件；纯空事件重新开始读取。
			if len(lineContent) == 0 {
				if !hasFields && !hasComment {
					break
				}
				if len(dataLines) == 0 {
					if eventName != "" {
						return anthropicSSEEvent{}, errAnthropicStreamFrameIncomplete
					}
					return anthropicSSEEvent{skip: true}, nil
				}
				return anthropicSSEEvent{
					name: eventName,
					data: bytes.Join(dataLines, []byte{'\n'}),
				}, nil
			}

			// 5. 注释行作为活动信号保留，但不进入协议转换器。
			if lineContent[0] == ':' {
				hasComment = true
				continue
			}
			hasFields = true
			fieldName, fieldValue := splitAnthropicSSEField(lineContent)
			switch fieldName {
			case "event":
				eventName = string(fieldValue)
			case "data":
				dataLines = append(dataLines, bytes.Clone(fieldValue))
			}
		}
	}
}

// readAnthropicSSELine 在事件剩余上限内读取一整行。
func readAnthropicSSELine(reader *bufio.Reader, remaining int) ([]byte, error) {
	// 1. 非正剩余空间表示当前事件已经达到硬上限。
	if remaining <= 0 {
		return nil, errAnthropicStreamEventTooLarge
	}

	// 2. 行跨越内部缓冲区时累计多个片段，并持续检查总长度。
	line := make([]byte, 0, min(remaining, anthropicStreamReaderBytes))
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > remaining {
			return nil, errAnthropicStreamEventTooLarge
		}
		line = append(line, fragment...)
		switch {
		case err == nil:
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return line, err
		}
	}
}

// trimAnthropicSSELineEnding 去除单行的 LF 或 CRLF 终止符。
func trimAnthropicSSELineEnding(line []byte) []byte {
	// 1. 先去除 LF，再去除可选 CR，其他字节保持原样。
	line = bytes.TrimSuffix(line, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	return line
}

// splitAnthropicSSEField 按 SSE 规则拆分字段名和可选值。
func splitAnthropicSSEField(line []byte) (string, []byte) {
	// 1. 没有冒号的行只有字段名，值为空。
	colonIndex := bytes.IndexByte(line, ':')
	if colonIndex < 0 {
		return string(line), nil
	}

	// 2. 冒号后的单个空格不属于字段值。
	fieldName := string(line[:colonIndex])
	fieldValue := line[colonIndex+1:]
	if len(fieldValue) > 0 && fieldValue[0] == ' ' {
		fieldValue = fieldValue[1:]
	}
	return fieldName, fieldValue
}
