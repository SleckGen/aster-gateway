package openai

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aster-gateway/internal/provider"
)

// 通用流式读取边界限制 SSE 读取器的预取内存。
const (
	// eventStreamReaderBytes 是 SSE 读取器的初始缓冲区大小。
	eventStreamReaderBytes = 32 << 10
)

// 通用流式协议哨兵错误只用于内部分类，不包含上游事件内容。
var (
	// errEventStreamEventTooLarge 表示单个 SSE 事件超过协议指定的内存硬上限。
	errEventStreamEventTooLarge = errors.New("event stream event exceeds limit")
	// errEventStreamEnded 表示上游未发送协议终止事件就结束响应。
	errEventStreamEnded = errors.New("event stream ended before terminal event")
)

// StreamEvent 保存一个已经完成协议校验的原始 SSE 事件。
type StreamEvent struct {
	// Bytes 是包含原始字段、换行和事件结束空行的完整字节。
	Bytes []byte
	// Done 表示当前事件是所属协议定义的终止事件。
	Done bool
}

// StreamEventValidator 校验一个完整 SSE 事件并标识协议终止事件。
//
// 实现不得修改 rawEvent 与 dataLines；除把 rawEvent 原样放入返回事件外，不得在调用结束后持有它们。
type StreamEventValidator func(rawEvent []byte, dataLines [][]byte) (StreamEvent, error)

// eventStreamSpec 描述某个上游协议打开 SSE 流所需的固定参数。
type eventStreamSpec struct {
	// relativePath 是相对于渠道 BaseURL 的受信 API 路径。
	relativePath string
	// requestBody 是已经由具体协议解析器校验的原始 JSON 请求。
	requestBody []byte
	// maxEventBytes 是该协议允许的单个完整 SSE 事件最大字节数。
	maxEventBytes int
	// validateEvent 校验具体协议的数据负载并识别终止事件。
	validateEvent StreamEventValidator
}

// streamEventValidationError 标记具体协议校验器拒绝了一个完整 SSE 事件。
type streamEventValidationError struct {
	// cause 是协议层固定哨兵错误，不包含上游事件内容。
	cause error
}

// Error 返回不泄露上游负载的稳定错误文本。
func (e *streamEventValidationError) Error() string {
	// 1. 错误文本只描述失败阶段，具体协议原因通过 Unwrap 提供给内部测试和分类。
	return "invalid event stream event"
}

// Unwrap 返回具体协议校验器提供的固定原因。
func (e *streamEventValidationError) Unwrap() error {
	// 1. 保留 errors.Is 对既有协议哨兵错误的兼容性。
	return e.cause
}

// eventStreamResult 是后台读取器交付给 Next 的单个结果。
type eventStreamResult struct {
	// event 是成功解析的完整事件。
	event StreamEvent
	// err 是不包含事件原文的读取或协议错误。
	err error
}

// EventStream 管理单次上游 SSE 响应的读取、超时和取消生命周期。
type EventStream struct {
	// body 是当前流独占的上游响应正文。
	body io.ReadCloser
	// reader 按 SSE 行边界读取上游正文。
	reader *bufio.Reader
	// ctx 同时继承下游取消并限制整段流最大时长。
	ctx context.Context
	// cancel 主动终止派生上下文。
	cancel context.CancelFunc
	// idleTimeout 限制等待下一个完整事件的时长。
	idleTimeout time.Duration
	// maxEventBytes 限制单个完整 SSE 事件占用的内存。
	maxEventBytes int
	// validateEvent 校验协议负载并识别协议终止事件。
	validateEvent StreamEventValidator
	// results 使用无缓冲交付，使读取器最多预解析一个完整事件。
	results chan eventStreamResult
	// nextMu 串行化 Next，保证终止状态和事件顺序没有竞态。
	nextMu sync.Mutex
	// idleActivity 通知空闲监视器已经解析出新的完整事件。
	idleActivity chan struct{}
	// idleStop 通知空闲监视器正常停止。
	idleStop chan struct{}
	// idleStopOnce 保证停止信号只关闭一次。
	idleStopOnce sync.Once
	// idleTimedOut 标识当前流是否由事件空闲时限主动终止。
	idleTimedOut atomic.Bool
	// closeOnce 保证正文和上下文只关闭一次。
	closeOnce sync.Once
	// closeErr 保存首次关闭正文的结果。
	closeErr error
	// completed 表示调用方已经收到协议终止事件。
	completed bool
}

// openEventStream 使用受信相对路径和协议校验器打开一次上游 SSE 请求。
func (c *Client) openEventStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	spec eventStreamSpec,
) (*EventStream, error) {
	// 1. 只接受 OpenAI 渠道、非空凭据和完整的协议固定参数。
	if channel.Channel.Provider != provider.KindOpenAI ||
		len(spec.requestBody) == 0 ||
		strings.TrimSpace(spec.relativePath) == "" ||
		spec.maxEventBytes <= 0 ||
		spec.validateEvent == nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	if channel.Credential == "" {
		return nil, &Error{Kind: ErrAuthentication}
	}

	// 2. 使用受信相对路径构造端点，并从调用方上下文派生整段流最大时长。
	endpoint, err := apiEndpoint(channel.Channel.BaseURL, spec.relativePath)
	if err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	streamContext, cancel := context.WithTimeout(ctx, c.streamMaxDuration)
	upstreamRequest, err := http.NewRequestWithContext(
		streamContext,
		http.MethodPost,
		endpoint,
		bytes.NewReader(spec.requestBody),
	)
	if err != nil {
		cancel()
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	// 协议请求只发送必要白名单头，并禁用自动压缩以保持事件刷新边界。
	upstreamRequest.Header.Set("Authorization", "Bearer "+channel.Credential)
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "text/event-stream")
	upstreamRequest.Header.Set("Accept-Encoding", "identity")
	upstreamRequest.Header.Set("User-Agent", c.userAgent)

	// 3. 打开阶段使用独立计时器限制连接、请求上传和响应头等待。
	openTimerDone := make(chan struct{})
	openTimer := time.AfterFunc(c.streamOpenTimeout, func() {
		cancel()
		close(openTimerDone)
	})
	// 流式路径只发送一次请求，不执行可能重复生成或计费的重试。
	response, err := c.streamHTTPClient.Do(upstreamRequest)
	if !openTimer.Stop() {
		// 计时回调可能与 Do 返回并发，等待回调完成后再判定和释放响应。
		<-openTimerDone
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if ctx.Err() != nil {
			return nil, classifyEventStreamRequestError(ctx, streamContext, ctx.Err())
		}
		return nil, &Error{Kind: ErrTimeout}
	}
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		cancel()
		return nil, classifyEventStreamRequestError(ctx, streamContext, err)
	}
	if response == nil || response.Body == nil {
		cancel()
		return nil, &Error{Kind: ErrInvalidResponse}
	}

	// 4. 非 200 状态仍使用受限错误正文完成安全分类。
	if response.StatusCode != http.StatusOK {
		return nil, c.readEventStreamUpstreamError(
			ctx,
			streamContext,
			cancel,
			response,
		)
	}

	// 5. 成功响应必须明确声明 SSE 媒体类型，其他响应在提交下游前拒绝。
	mediaType, _, mediaTypeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaTypeErr != nil || mediaType != "text/event-stream" {
		_ = response.Body.Close()
		cancel()
		return nil, &Error{Kind: ErrInvalidResponse}
	}

	// 6. 流对象取得正文所有权，并启动单一后台解析协程与空闲监视器。
	stream := &EventStream{
		body:          response.Body,
		reader:        bufio.NewReaderSize(response.Body, eventStreamReaderBytes),
		ctx:           streamContext,
		cancel:        cancel,
		idleTimeout:   c.streamIdleTimeout,
		maxEventBytes: spec.maxEventBytes,
		validateEvent: spec.validateEvent,
		results:       make(chan eventStreamResult),
		idleActivity:  make(chan struct{}, 1),
		idleStop:      make(chan struct{}),
	}
	go stream.watchIdleTimeout()
	go stream.readEvents()
	return stream, nil
}

// readEventStreamUpstreamError 在受限时长内读取并分类非成功响应。
func (c *Client) readEventStreamUpstreamError(
	parentContext context.Context,
	streamContext context.Context,
	cancel context.CancelFunc,
	response *http.Response,
) error {
	// 1. 错误正文读取放入单一协程，使空闲计时和下游取消可以主动关闭 Body。
	result := make(chan error, 1)
	go func() {
		result <- readUpstreamError(streamContext, response)
	}()
	errorBodyTimer := time.NewTimer(c.streamIdleTimeout)
	defer stopTimer(errorBodyTimer)

	// 2. 任一终止分支都取消请求并关闭响应正文。
	closeResponse := func() {
		cancel()
		_ = response.Body.Close()
	}
	select {
	case upstreamErr := <-result:
		closeResponse()
		if parentContext.Err() != nil {
			return classifyEventStreamRequestError(
				parentContext,
				streamContext,
				parentContext.Err(),
			)
		}
		return upstreamErr
	case <-parentContext.Done():
		contextErr := parentContext.Err()
		closeResponse()
		return classifyEventStreamRequestError(
			parentContext,
			streamContext,
			contextErr,
		)
	case <-streamContext.Done():
		contextErr := streamContext.Err()
		closeResponse()
		return classifyEventStreamContextError(contextErr)
	case <-errorBodyTimer.C:
		closeResponse()
		return &Error{Kind: ErrTimeout}
	}
}

// Next 等待并返回下一个完整 SSE 事件。
func (s *EventStream) Next() (StreamEvent, error) {
	// 1. 导出的流对象串行化消费，避免并发 Next 打乱事件和终止状态。
	s.nextMu.Lock()
	defer s.nextMu.Unlock()

	// 2. 协议终止事件已交付后不再读取上游或重复交付。
	if s.completed {
		return StreamEvent{}, io.EOF
	}
	if s.ctx.Err() != nil {
		contextErr := s.streamContextError()
		_ = s.Close()
		return StreamEvent{}, contextErr
	}

	// 3. 等待后台读取结果，并让上下文截止优先于同时就绪的事件。
	select {
	case <-s.ctx.Done():
		contextErr := s.streamContextError()
		_ = s.Close()
		return StreamEvent{}, contextErr
	case result, ok := <-s.results:
		if s.ctx.Err() != nil {
			contextErr := s.streamContextError()
			_ = s.Close()
			return StreamEvent{}, contextErr
		}
		if !ok {
			if s.ctx.Err() != nil {
				return StreamEvent{}, s.streamContextError()
			}
			return StreamEvent{}, &Error{Kind: ErrInvalidResponse}
		}
		if result.err != nil {
			classifiedErr := s.classifyReadError(result.err)
			_ = s.Close()
			return StreamEvent{}, classifiedErr
		}
		if result.event.Done {
			s.completed = true
		}
		return result.event, nil
	}
}

// Close 幂等取消上游请求并关闭响应正文。
func (s *EventStream) Close() error {
	// 1. 先停止空闲监视器，再取消请求上下文并关闭正文。
	s.closeOnce.Do(func() {
		s.stopIdleWatchdog()
		s.cancel()
		s.closeErr = s.body.Close()
	})
	return s.closeErr
}

// readEvents 在单一后台协程中解析事件并通过无缓冲通道施加背压。
func (s *EventStream) readEvents() {
	// 1. 退出时关闭结果通道，让等待方能够识别异常终止。
	defer close(s.results)
	for {
		// 2. 使用当前协议的事件上限和校验器读取一个完整 SSE 事件。
		event, err := readEventStreamEvent(
			s.reader,
			s.maxEventBytes,
			s.validateEvent,
		)
		if err != nil || event.Done {
			s.stopIdleWatchdog()
		} else {
			s.signalIdleActivity()
		}
		// 上下文结束后不再交付已经排队或刚解析出的事件。
		if s.ctx.Err() != nil {
			return
		}

		// 3. 无缓冲交付只允许预解析一个事件，并在取消时解除发送阻塞。
		result := eventStreamResult{event: event, err: err}
		select {
		case s.results <- result:
		case <-s.ctx.Done():
			return
		}

		// 4. 错误或协议终止事件都是读取协程的终止条件。
		if err != nil || event.Done {
			return
		}
	}
}

// watchIdleTimeout 从流打开和每个完整事件开始计算独立空闲时限。
func (s *EventStream) watchIdleTimeout() {
	// 1. 首个计时周期限制成功响应头之后等待首事件的时间。
	idleTimer := time.NewTimer(s.idleTimeout)
	defer stopTimer(idleTimer)
	for {
		select {
		case <-idleTimer.C:
			// 2. 空闲到期先记录原因，再关闭正文和请求上下文。
			s.idleTimedOut.Store(true)
			_ = s.Close()
			return
		case <-s.idleActivity:
			// 3. 每个完整普通事件都从当前时刻重置空闲周期。
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(s.idleTimeout)
		case <-s.idleStop:
			return
		case <-s.ctx.Done():
			return
		}
	}
}

// signalIdleActivity 非阻塞通知监视器重置事件空闲计时。
func (s *EventStream) signalIdleActivity() {
	// 1. 容量一通道会合并突发信号，且不会阻塞正文读取协程。
	select {
	case s.idleActivity <- struct{}{}:
	default:
	}
}

// stopIdleWatchdog 幂等停止事件空闲监视器。
func (s *EventStream) stopIdleWatchdog() {
	// 1. 关闭通道可以同时唤醒等待计时器和活动信号的监视器。
	s.idleStopOnce.Do(func() {
		close(s.idleStop)
	})
}

// streamContextError 返回当前流上下文对应的稳定终止分类。
func (s *EventStream) streamContextError() error {
	// 1. 事件空闲到期使用取消上下文实现，因此必须优先于 context.Canceled 判断。
	if s.idleTimedOut.Load() {
		return &Error{Kind: ErrTimeout}
	}
	return classifyEventStreamContextError(s.ctx.Err())
}

// classifyReadError 把流正文读取结果转换为稳定错误分类。
func (s *EventStream) classifyReadError(err error) error {
	// 1. 上下文状态优先于底层连接错误，避免把超时或下游取消误报为上游异常。
	if s.ctx.Err() != nil {
		return s.streamContextError()
	}

	// 2. 分帧和协议校验失败属于无效响应，网络超时和其他读取故障分别分类。
	var validationErr *streamEventValidationError
	switch {
	case errors.As(err, &validationErr),
		errors.Is(err, errEventStreamEventTooLarge),
		errors.Is(err, errEventStreamEnded):
		return &Error{Kind: ErrInvalidResponse}
	case isTimeout(s.ctx, err):
		return &Error{Kind: ErrTimeout}
	default:
		return &Error{Kind: ErrUnavailable}
	}
}

// classifyEventStreamRequestError 分类打开流阶段的网络、超时和取消错误。
func classifyEventStreamRequestError(
	parentContext context.Context,
	streamContext context.Context,
	err error,
) error {
	// 1. 下游主动取消需要原样返回，HTTP 层会静默结束而不是尝试写故障响应。
	if errors.Is(parentContext.Err(), context.Canceled) {
		return context.Canceled
	}

	// 2. 调用方截止、流最大时长和响应头网络超时统一映射为上游超时。
	if errors.Is(parentContext.Err(), context.DeadlineExceeded) ||
		errors.Is(streamContext.Err(), context.DeadlineExceeded) ||
		isTimeout(streamContext, err) {
		return &Error{Kind: ErrTimeout}
	}
	return &Error{Kind: ErrUnavailable}
}

// classifyEventStreamContextError 分类流生命周期上下文结束原因。
func classifyEventStreamContextError(err error) error {
	// 1. 截止时间是可向调用方映射的上游超时，主动取消由 HTTP 层静默处理。
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: ErrTimeout}
	}
	return context.Canceled
}

// readEventStreamEvent 按指定上限分帧并校验一个完整 SSE 事件。
func readEventStreamEvent(
	reader *bufio.Reader,
	maxEventBytes int,
	validateEvent StreamEventValidator,
) (StreamEvent, error) {
	// 1. 内核拒绝缺失的协议边界，避免产生无上限读取或未校验事件。
	if maxEventBytes <= 0 || validateEvent == nil {
		return StreamEvent{}, &streamEventValidationError{
			cause: errors.New("invalid event stream configuration"),
		}
	}

	// 2. 外层循环跳过不携带任何字段的纯空事件。
	for {
		rawEvent := make([]byte, 0, min(512, maxEventBytes))
		dataLines := make([][]byte, 0, 1)
		hasFields := false

		for {
			// 3. 按剩余事件容量读取一行，防止超长单行或多行累计突破上限。
			line, err := readEventStreamLine(
				reader,
				maxEventBytes-len(rawEvent),
			)
			if err != nil {
				if errors.Is(err, errEventStreamEventTooLarge) {
					return StreamEvent{}, err
				}
				// SSE 事件必须由空行完成，任何 EOF 都不能替代协议终止事件。
				if errors.Is(err, io.EOF) {
					return StreamEvent{}, errEventStreamEnded
				}
				return StreamEvent{}, err
			}
			rawEvent = append(rawEvent, line...)
			lineContent := trimEventStreamLineEnding(line)

			// 4. 空行结束当前事件，纯空事件不交付给协议校验器。
			if len(lineContent) == 0 {
				if !hasFields {
					break
				}
				event, validationErr := validateEvent(rawEvent, dataLines)
				if validationErr != nil {
					return StreamEvent{}, &streamEventValidationError{
						cause: validationErr,
					}
				}
				return event, nil
			}
			hasFields = true

			// 5. 注释行和未知 SSE 字段保留在原始事件中，data 字段提供给协议校验器。
			if lineContent[0] == ':' {
				continue
			}
			fieldName, fieldValue := splitEventStreamField(lineContent)
			if fieldName == "data" {
				dataLines = append(dataLines, bytes.Clone(fieldValue))
			}
		}
	}
}

// readEventStreamLine 在事件剩余上限内读取一整行。
func readEventStreamLine(reader *bufio.Reader, remaining int) ([]byte, error) {
	// 1. 非正剩余空间表示当前事件已经到达硬上限，不能继续读取。
	if remaining <= 0 {
		return nil, errEventStreamEventTooLarge
	}

	// 2. 跨越 bufio 内部缓冲区时累计多个片段，并持续检查总长度。
	line := make([]byte, 0, min(remaining, eventStreamReaderBytes))
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > remaining {
			return nil, errEventStreamEventTooLarge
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

// trimEventStreamLineEnding 去除单行的 LF 或 CRLF 终止符。
func trimEventStreamLineEnding(line []byte) []byte {
	// 1. 先去除 LF，再去除可选 CR，其他原始字节保持不变。
	line = bytes.TrimSuffix(line, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	return line
}

// splitEventStreamField 按 SSE 规则拆分字段名和可选值。
func splitEventStreamField(line []byte) (string, []byte) {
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

// stopTimer 安全停止计时器并在必要时排空已触发信号。
func stopTimer(timer *time.Timer) {
	// 1. 当前计时器只有一个接收方，停止失败时非阻塞排空即可。
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}
