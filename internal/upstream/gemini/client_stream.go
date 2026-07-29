package gemini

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

// Gemini 流式传输边界限制事件内存和默认连接生命周期。
const (
	// geminiStreamReaderBytes 是 SSE 行读取器的初始缓冲区大小。
	geminiStreamReaderBytes = 32 << 10
	// maxGeminiStreamEventBytes 是单个完整 Gemini SSE 事件允许的最大字节数。
	maxGeminiStreamEventBytes = 2 << 20
	// defaultGeminiStreamOpenTimeout 是简化构造器使用的连接打开时限。
	defaultGeminiStreamOpenTimeout = 15 * time.Second
	// defaultGeminiStreamIdleTimeout 是简化构造器使用的事件空闲时限。
	defaultGeminiStreamIdleTimeout = time.Minute
	// defaultGeminiStreamMaxDuration 是简化构造器使用的单次流最大时长。
	defaultGeminiStreamMaxDuration = 10 * time.Minute
)

// Gemini 流式传输内部错误只描述固定阶段，不包含请求或事件内容。
var (
	// errGeminiStreamOpenTimeout 表示连接、上传或响应头等待超过打开时限。
	errGeminiStreamOpenTimeout = errors.New("Gemini stream open timeout")
	// errGeminiStreamIdleTimeout 表示等待下一个完整 SSE 事件超过空闲时限。
	errGeminiStreamIdleTimeout = errors.New("Gemini stream idle timeout")
	// errGeminiStreamMaxDuration 表示流的完整生命周期超过最大时长。
	errGeminiStreamMaxDuration = errors.New("Gemini stream maximum duration exceeded")
	// errGeminiStreamEventTooLarge 表示单个完整 SSE 事件超过内存硬上限。
	errGeminiStreamEventTooLarge = errors.New("Gemini stream event exceeds limit")
	// errGeminiStreamFrameIncomplete 表示 SSE 事件未由空行完整结束。
	errGeminiStreamFrameIncomplete = errors.New("Gemini stream event is incomplete")
)

// StreamingClient 调用 Gemini streamGenerateContent SSE 接口并输出 OpenAI 兼容事件。
type StreamingClient struct {
	// httpClient 是禁用总超时、拒绝重定向且保留调用方 TLS 配置的独立客户端。
	httpClient *http.Client
	// userAgent 标识当前网关版本但不包含渠道或凭据信息。
	userAgent string
	// openTimeout 限制连接、请求上传和响应头返回的完整打开阶段。
	openTimeout time.Duration
	// idleTimeout 限制等待下一个完整 Gemini SSE 事件的时长。
	idleTimeout time.Duration
	// maxDuration 限制单次流式请求的完整生命周期。
	maxDuration time.Duration
	// now 提供 OpenAI 流式 created 字段，测试可以注入固定时钟。
	now func() time.Time
}

// StreamingClientOptions 描述 Gemini 流式客户端的传输和生命周期边界。
type StreamingClientOptions struct {
	// HTTPClient 提供 TLS Transport；构造器会复制并覆盖重定向、Cookie 与总超时策略。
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

// geminiSSEEvent 保存一个完成分帧但尚未转换的 Gemini 事件。
type geminiSSEEvent struct {
	// data 是按照 SSE 规则用换行拼接后的 data 字段。
	data []byte
	// skip 表示事件只包含注释或控制字段，不进入协议转换器。
	skip bool
}

// generateContentStreamResult 是后台读取器向 Next 交付的一组转换结果。
type generateContentStreamResult struct {
	// events 保存一个 Gemini 输入事件或最终 EOF 生成的零个或多个 OpenAI 事件。
	events []StreamEvent
}

// GenerateContentStream 管理单次 Gemini SSE 响应的读取、转换、超时和取消。
type GenerateContentStream struct {
	// body 是当前流独占的上游响应正文。
	body io.ReadCloser
	// reader 按 SSE 行边界读取上游正文。
	reader *bufio.Reader
	// converter 串行校验 Gemini 事件并生成 OpenAI 事件。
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
	results chan generateContentStreamResult
	// nextMu 串行化 Next，并保护 pending 的交付顺序。
	nextMu sync.Mutex
	// pending 保存同一 Gemini 输入事件生成但尚未交付的额外 OpenAI 事件。
	pending []StreamEvent
	// stateMu 保护读取协程和调用协程共享的终止状态。
	stateMu sync.Mutex
	// completed 表示已经通过转换器验证正常 EOF。
	completed bool
	// finalErr 保存流的稳定终止错误；正常完成时为空。
	finalErr error
	// closeOnce 保证上下文和响应正文只关闭一次。
	closeOnce sync.Once
	// closeErr 保存首次关闭响应正文的结果。
	closeErr error
}

// NewStreamingClient 使用安全默认时限创建 Gemini 流式客户端。
func NewStreamingClient(httpClient *http.Client, userAgent string) (*StreamingClient, error) {
	// 1. 简化构造器委托完整选项构造器，避免维护两套传输校验。
	return NewStreamingClientWithOptions(StreamingClientOptions{
		HTTPClient:  httpClient,
		UserAgent:   userAgent,
		OpenTimeout: defaultGeminiStreamOpenTimeout,
		IdleTimeout: defaultGeminiStreamIdleTimeout,
		MaxDuration: defaultGeminiStreamMaxDuration,
		Now:         time.Now,
	})
}

// NewStreamingClientWithOptions 校验依赖并创建独立 Gemini 流式客户端。
func NewStreamingClientWithOptions(options StreamingClientOptions) (*StreamingClient, error) {
	// 1. 流式传输必须使用可复制的标准 HTTP 客户端，以便强制安全策略。
	if options.HTTPClient == nil {
		return nil, errors.New("Gemini streaming HTTP client must not be nil")
	}

	// 2. User-Agent 必须是非空可打印 ASCII，不能把控制字符写入请求头。
	userAgent := strings.TrimSpace(options.UserAgent)
	if userAgent == "" || !validGeminiHeaderValue(userAgent) {
		return nil, errors.New("Gemini streaming User-Agent must be a printable ASCII value")
	}

	// 3. 所有时限必须为正，最大时长必须覆盖打开和事件空闲阶段。
	if options.OpenTimeout <= 0 ||
		options.IdleTimeout <= 0 ||
		options.MaxDuration <= 0 ||
		options.MaxDuration < options.OpenTimeout ||
		options.MaxDuration < options.IdleTimeout {
		return nil, errors.New("Gemini streaming timeouts are invalid")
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

// CreateChatCompletionStream 转换规范化请求并打开一次 Gemini GenerateContent SSE 流。
func (c *StreamingClient) CreateChatCompletionStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request modelapi.ChatRequest,
) (*GenerateContentStream, error) {
	// 1. 公开流入口只接受明确请求 SSE 的规范化聊天请求。
	if c == nil || ctx == nil || !request.Stream {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 2. 复用统一转换器生成原生 GenerateContent 请求。
	nativeRequest, err := ConvertChatRequest(request)
	if err != nil {
		return nil, err
	}
	if !nativeRequest.Stream {
		return nil, &Error{Kind: ErrInvalidRequest}
	}

	// 3. include_usage 只交给下游流转换器，不进入 Gemini 请求正文。
	return c.openGenerateContentStream(ctx, channel, nativeRequest)
}

// openGenerateContentStream 校验原生请求并取得 Gemini SSE 响应正文所有权。
func (c *StreamingClient) openGenerateContentStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	request GenerateContentRequest,
) (*GenerateContentStream, error) {
	// 1. 只接受启用的 Gemini 渠道、合法凭据和完整流式原生请求。
	if c == nil ||
		ctx == nil ||
		channel.Channel.Provider != provider.KindGemini ||
		channel.Channel.Status != provider.StatusActive ||
		!request.Stream ||
		!validGeminiModelIdentifier(request.Model) ||
		len(request.Contents) == 0 {
		return nil, &Error{Kind: ErrInvalidRequest}
	}
	if channel.Credential == "" || !validGeminiHeaderValue(channel.Credential) {
		return nil, &Error{Kind: ErrAuthentication}
	}

	// 2. 使用安全 URL 结构追加固定流式路径，并只序列化一次原生请求。
	endpoint, err := geminiGenerateContentEndpoint(
		channel.Channel.BaseURL,
		request.Model,
		true,
	)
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
		cancel(errGeminiStreamMaxDuration)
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

	// 4. 只设置 Gemini 流式协议白名单头，并禁用自动压缩以保持事件边界。
	upstreamRequest.Header.Set("x-goog-api-key", channel.Credential)
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "text/event-stream")
	upstreamRequest.Header.Set("Accept-Encoding", "identity")
	upstreamRequest.Header.Set("User-Agent", c.userAgent)

	// 5. 打开计时器覆盖连接、请求上传和响应头等待；请求只发送一次且不重试。
	openTimerDone := make(chan struct{})
	openTimer := time.AfterFunc(c.openTimeout, func() {
		cancel(errGeminiStreamOpenTimeout)
		close(openTimerDone)
	})
	response, err := c.httpClient.Do(upstreamRequest)
	if !openTimer.Stop() {
		<-openTimerDone
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		maxTimer.Stop()
		return nil, classifyGeminiStreamContext(streamContext)
	}
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		maxTimer.Stop()
		classifiedErr := classifyGeminiStreamRequestError(ctx, streamContext, err)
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
		return nil, c.readGenerateContentStreamUpstreamError(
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
	stream := &GenerateContentStream{
		body:        response.Body,
		reader:      bufio.NewReaderSize(response.Body, geminiStreamReaderBytes),
		converter:   NewStreamConverter(request.Model, request.IncludeUsage, c.now),
		ctx:         streamContext,
		cancel:      cancel,
		maxTimer:    maxTimer,
		idleTimeout: c.idleTimeout,
		results:     make(chan generateContentStreamResult),
	}
	go stream.readEvents()
	return stream, nil
}

// readGenerateContentStreamUpstreamError 在固定大小和事件空闲时限内分类非成功响应。
func (c *StreamingClient) readGenerateContentStreamUpstreamError(
	streamContext context.Context,
	cancel context.CancelCauseFunc,
	maxTimer *time.Timer,
	response *http.Response,
) error {
	// 1. 错误正文读取放入容量一通道，使取消和计时分支不会遗留发送协程。
	result := make(chan error, 1)
	go func() {
		result <- readGeminiUpstreamError(streamContext, response)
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
			contextErr := classifyGeminiStreamContext(streamContext)
			finish(contextErr)
			return contextErr
		}
		sanitizedErr := sanitizeGeminiStreamingUpstreamError(upstreamErr)
		finish(sanitizedErr)
		return sanitizedErr
	case <-streamContext.Done():
		contextErr := classifyGeminiStreamContext(streamContext)
		finish(contextErr)
		return contextErr
	case <-errorBodyTimer.C:
		timeoutErr := &Error{Kind: ErrTimeout}
		finish(errGeminiStreamIdleTimeout)
		return timeoutErr
	}
}

// Next 返回下一个完整 OpenAI SSE 事件，并展开单个 Gemini 事件产生的多个输出。
func (s *GenerateContentStream) Next() (StreamEvent, error) {
	// 1. 串行化调用，保证 pending、错误和终止标记严格按转换顺序交付。
	s.nextMu.Lock()
	defer s.nextMu.Unlock()

	// 2. 优先交付已转换的额外输出，例如最终用量块和 `[DONE]`。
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
				return StreamEvent{}, classifyGeminiStreamContext(s.ctx)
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
			return StreamEvent{}, classifyGeminiStreamContext(s.ctx)
		}
	}
}

// Close 幂等取消上游请求并关闭响应正文。
func (s *GenerateContentStream) Close() error {
	// 1. 空流无需释放资源；有效流使用标准取消原因唤醒网络读取。
	if s == nil {
		return nil
	}
	return s.closeWithCause(context.Canceled)
}

// readEvents 串行分帧、严格校验并转换 Gemini SSE 数据事件。
func (s *GenerateContentStream) readEvents() {
	// 1. 只有读取协程关闭结果通道，避免取消与正常终止发生双重关闭。
	defer close(s.results)
	for {
		// 2. 每次实际正文读取都使用独立空闲计时，交付背压期间不计算上游空闲。
		event, err := s.readEventWithIdleTimeout()
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.finishAtEOF()
				return
			}
			s.finish(false, s.classifyReadError(err))
			return
		}
		if event.skip {
			continue
		}

		// 3. 每个 data 负载由转换器执行单值、重复键和状态序列校验。
		converted, err := s.converter.Convert(event.data)
		if err != nil {
			s.finish(false, &Error{Kind: ErrInvalidResponse})
			return
		}
		if streamEventsContainDone(converted) {
			s.finish(false, &Error{Kind: ErrInvalidResponse})
			return
		}
		if len(converted) == 0 {
			continue
		}

		// 4. 无缓冲交付保证最多保留一组已转换输出，并允许取消解除发送阻塞。
		if !s.deliver(converted) {
			s.finish(false, classifyGeminiStreamContext(s.ctx))
			return
		}
	}
}

// finishAtEOF 让转换器验证终态并交付最终用量与结束标记。
func (s *GenerateContentStream) finishAtEOF() {
	// 1. 正常 EOF 必须经过转换器确认已经看到合法 finish reason 或 prompt block。
	events, err := s.converter.Finish()
	if err != nil {
		s.finish(false, &Error{Kind: ErrInvalidResponse})
		return
	}

	// 2. 转换器应在最终输出中产生唯一 `[DONE]`，并可在此前产生用量块。
	if !validFinalStreamEvents(events) {
		s.finish(false, &Error{Kind: ErrInvalidResponse})
		return
	}
	if len(events) > 0 && !s.deliver(events) {
		s.finish(false, classifyGeminiStreamContext(s.ctx))
		return
	}

	// 3. 全部最终事件完成交付后发布正常完成状态并释放响应资源。
	s.finish(true, nil)
}

// deliver 把一组转换事件交付给 Next，并允许上下文取消解除背压。
func (s *GenerateContentStream) deliver(events []StreamEvent) bool {
	// 1. 调用方尚在读取时原样交付完整事件组，否则报告取消。
	select {
	case s.results <- generateContentStreamResult{events: events}:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// readEventWithIdleTimeout 在单次正文读取周围施加事件空闲时限。
func (s *GenerateContentStream) readEventWithIdleTimeout() (geminiSSEEvent, error) {
	// 1. 计时回调使用固定原因取消请求，使阻塞的网络读取立即返回。
	timerDone := make(chan struct{})
	idleTimer := time.AfterFunc(s.idleTimeout, func() {
		s.cancel(errGeminiStreamIdleTimeout)
		close(timerDone)
	})
	event, err := readGeminiSSEEvent(s.reader, maxGeminiStreamEventBytes)

	// 2. 到期回调若已经开始，等待原因写入完成并以超时优先于竞争事件。
	if !idleTimer.Stop() {
		<-timerDone
		return geminiSSEEvent{}, classifyGeminiStreamContext(s.ctx)
	}
	return event, err
}

// finish 保存终止状态并释放当前流拥有的全部传输资源。
func (s *GenerateContentStream) finish(completed bool, err error) {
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
func (s *GenerateContentStream) state() (bool, error) {
	// 1. 使用互斥读取，避免 Next 与后台读取协程发生数据竞态。
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.completed, s.finalErr
}

// closeWithCause 使用指定原因幂等终止上下文并关闭响应正文。
func (s *GenerateContentStream) closeWithCause(cause error) error {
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
func (s *GenerateContentStream) classifyReadError(err error) error {
	// 1. 上下文原因优先，避免把空闲、最大时长或下游取消误报为协议错误。
	if s.ctx.Err() != nil {
		return classifyGeminiStreamContext(s.ctx)
	}

	// 2. 分帧和大小问题属于无效响应，其他读取故障属于不可用。
	switch {
	case errors.Is(err, errGeminiStreamEventTooLarge),
		errors.Is(err, errGeminiStreamFrameIncomplete):
		return &Error{Kind: ErrInvalidResponse}
	case isGeminiTimeout(s.ctx, err):
		return &Error{Kind: ErrTimeout}
	default:
		return &Error{Kind: ErrUnavailable}
	}
}

// classifyGeminiStreamRequestError 分类打开流阶段的网络、取消和超时错误。
func classifyGeminiStreamRequestError(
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
		errors.Is(context.Cause(streamContext), errGeminiStreamOpenTimeout) ||
		errors.Is(context.Cause(streamContext), errGeminiStreamMaxDuration) ||
		isGeminiTimeout(streamContext, err) {
		return &Error{Kind: ErrTimeout}
	}
	return &Error{Kind: ErrUnavailable}
}

// classifyGeminiStreamContext 把带原因上下文转换为稳定流终止分类。
func classifyGeminiStreamContext(ctx context.Context) error {
	// 1. 所有内部时限和调用方截止统一为上游超时。
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, errGeminiStreamOpenTimeout),
		errors.Is(cause, errGeminiStreamIdleTimeout),
		errors.Is(cause, errGeminiStreamMaxDuration),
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

// sanitizeGeminiStreamingUpstreamError 复制并限制错误中的上游诊断标识。
func sanitizeGeminiStreamingUpstreamError(err error) error {
	// 1. 非 Gemini 结构错误直接保持现有稳定分类。
	var upstreamErr *Error
	if !errors.As(err, &upstreamErr) || upstreamErr == nil {
		return err
	}

	// 2. 复制值后再次限制请求标识和 RPC 状态，绝不保存原始诊断字符串。
	sanitized := *upstreamErr
	sanitized.RequestID = safeDiagnosticToken(upstreamErr.RequestID, 128)
	sanitized.RPCStatus = safeDiagnosticToken(upstreamErr.RPCStatus, 64)
	return &sanitized
}

// streamEventsContainDone 判断一组转换结果是否包含终止标记。
func streamEventsContainDone(events []StreamEvent) bool {
	// 1. 转换器只应在 Finish 的最后一个输出上设置 Done。
	for _, event := range events {
		if event.Done {
			return true
		}
	}
	return false
}

// validFinalStreamEvents 判断最终输出是否仅在最后一个非空事件上设置一次 Done。
func validFinalStreamEvents(events []StreamEvent) bool {
	// 1. 最终输出必须至少包含 `[DONE]`，且每个事件都必须携带完整字节。
	if len(events) == 0 {
		return false
	}
	doneCount := 0
	for index, event := range events {
		if len(event.Bytes) == 0 {
			return false
		}
		if !event.Done {
			continue
		}
		doneCount++
		if index != len(events)-1 {
			return false
		}
	}

	// 2. 恰好一个终止标记可防止重复结束或结束后的输出。
	return doneCount == 1
}

// readGeminiSSEEvent 按固定上限读取一个完整 Gemini SSE 事件。
func readGeminiSSEEvent(
	reader *bufio.Reader,
	maxEventBytes int,
) (geminiSSEEvent, error) {
	// 1. 缺失读取器或非正上限属于本地协议配置错误。
	if reader == nil || maxEventBytes <= 0 {
		return geminiSSEEvent{}, errGeminiStreamFrameIncomplete
	}

	// 2. 外层循环跳过不携带字段的纯空事件。
	for {
		totalBytes := 0
		hasFields := false
		hasComment := false
		dataLines := make([][]byte, 0, 1)

		for {
			// 3. 按事件剩余容量读取完整一行，禁止超长单行或多行累计超限。
			line, err := readGeminiSSELine(reader, maxEventBytes-totalBytes)
			if err != nil {
				if errors.Is(err, io.EOF) {
					if len(line) == 0 && !hasFields && !hasComment {
						return geminiSSEEvent{}, io.EOF
					}
					return geminiSSEEvent{}, errGeminiStreamFrameIncomplete
				}
				return geminiSSEEvent{}, err
			}
			totalBytes += len(line)
			lineContent := trimGeminiSSELineEnding(line)

			// 4. 空行结束当前事件；控制或注释事件保持静默。
			if len(lineContent) == 0 {
				if !hasFields && !hasComment {
					break
				}
				if len(dataLines) == 0 {
					return geminiSSEEvent{skip: true}, nil
				}
				return geminiSSEEvent{
					data: bytes.Join(dataLines, []byte{'\n'}),
				}, nil
			}

			// 5. 注释行作为活动信号保留，但不进入协议转换器。
			if lineContent[0] == ':' {
				hasComment = true
				continue
			}
			hasFields = true
			fieldName, fieldValue := splitGeminiSSEField(lineContent)
			if fieldName == "data" {
				dataLines = append(dataLines, bytes.Clone(fieldValue))
			}
		}
	}
}

// readGeminiSSELine 在事件剩余上限内读取一整行。
func readGeminiSSELine(reader *bufio.Reader, remaining int) ([]byte, error) {
	// 1. 非正剩余空间表示当前事件已经达到硬上限。
	if remaining <= 0 {
		return nil, errGeminiStreamEventTooLarge
	}

	// 2. 行跨越内部缓冲区时累计多个片段，并持续检查总长度。
	line := make([]byte, 0, min(remaining, geminiStreamReaderBytes))
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > remaining {
			return nil, errGeminiStreamEventTooLarge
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

// trimGeminiSSELineEnding 去除单行的 LF 或 CRLF 终止符。
func trimGeminiSSELineEnding(line []byte) []byte {
	// 1. 先去除 LF，再去除可选 CR，其他字节保持原样。
	line = bytes.TrimSuffix(line, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	return line
}

// splitGeminiSSEField 按 SSE 规则拆分字段名和可选值。
func splitGeminiSSEField(line []byte) (string, []byte) {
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
