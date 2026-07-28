package openai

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
	"sync/atomic"
	"time"

	"aster-gateway/internal/provider"
)

// 流式 Chat Completions 边界限制单个事件内存和读取器预取。
const (
	// maxChatCompletionStreamEventBytes 是单个完整 SSE 事件允许的最大字节数。
	maxChatCompletionStreamEventBytes = 2 << 20
	// chatCompletionStreamReaderBytes 是流式读取器的初始缓冲区大小。
	chatCompletionStreamReaderBytes = 32 << 10
)

// 流式协议哨兵错误只用于内部分类，不包含上游事件内容。
var (
	// errInvalidChatCompletionStreamEvent 表示事件不符合 Chat Completions 契约。
	errInvalidChatCompletionStreamEvent = errors.New("invalid chat completion stream event")
	// errChatCompletionStreamEventTooLarge 表示单个事件超过内存硬上限。
	errChatCompletionStreamEventTooLarge = errors.New("chat completion stream event exceeds limit")
	// errChatCompletionStreamEnded 表示上游未发送终止事件就结束响应。
	errChatCompletionStreamEnded = errors.New("chat completion stream ended before done")
)

// ChatCompletionStreamEvent 保存一个已经完成协议校验的原始 SSE 事件。
type ChatCompletionStreamEvent struct {
	// Bytes 是包含原始字段、换行和事件结束空行的完整字节。
	Bytes []byte
	// Done 表示事件的 data 负载是官方 `[DONE]` 终止标记。
	Done bool
}

// chatCompletionStreamResult 是后台读取器交付给 Next 的单个结果。
type chatCompletionStreamResult struct {
	// event 是成功解析的完整事件。
	event ChatCompletionStreamEvent
	// err 是不包含事件原文的读取或协议错误。
	err error
}

// ChatCompletionStream 管理单次上游 SSE 响应的读取、超时和取消生命周期。
type ChatCompletionStream struct {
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
	// results 使用无缓冲交付，使读取器最多预解析一个完整事件。
	results chan chatCompletionStreamResult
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
	// completed 表示调用方已经收到 `[DONE]`。
	completed bool
}

// CreateChatCompletionStream 使用渠道 API Key 打开一次流式聊天生成请求。
func (c *Client) CreateChatCompletionStream(
	ctx context.Context,
	channel provider.ResolvedChannel,
	requestBody ChatCompletionRequest,
) (*ChatCompletionStream, error) {
	// 1. 只接受 OpenAI 渠道、非空凭据和由解析器构造的流式请求。
	if channel.Channel.Provider != provider.KindOpenAI ||
		len(requestBody.body) == 0 ||
		!requestBody.Streaming() {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	if channel.Credential == "" {
		return nil, &Error{Kind: ErrAuthentication}
	}

	// 2. 使用固定路径构造端点，并从调用方上下文派生整段流最大时长。
	endpoint, err := apiEndpoint(channel.Channel.BaseURL, "chat/completions")
	if err != nil {
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	streamContext, cancel := context.WithTimeout(ctx, c.streamMaxDuration)
	upstreamRequest, err := http.NewRequestWithContext(
		streamContext,
		http.MethodPost,
		endpoint,
		bytes.NewReader(requestBody.body),
	)
	if err != nil {
		cancel()
		return nil, &Error{Kind: ErrInvalidResponse}
	}
	// 只发送协议所需白名单头，并禁用自动压缩以保持事件刷新边界。
	upstreamRequest.Header.Set("Authorization", "Bearer "+channel.Credential)
	upstreamRequest.Header.Set("Content-Type", "application/json")
	upstreamRequest.Header.Set("Accept", "text/event-stream")
	upstreamRequest.Header.Set("Accept-Encoding", "identity")
	upstreamRequest.Header.Set("User-Agent", c.userAgent)

	// 3. 打开阶段使用独立计时器限制连接、请求上传和响应头等待；获得响应头后不再限制正文总时长。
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
			return nil, classifyChatCompletionStreamRequestError(
				ctx,
				streamContext,
				ctx.Err(),
			)
		}
		return nil, &Error{Kind: ErrTimeout}
	}
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		cancel()
		return nil, classifyChatCompletionStreamRequestError(ctx, streamContext, err)
	}

	// 4. 非 200 状态仍使用受限错误正文完成安全分类。
	if response.StatusCode != http.StatusOK {
		return nil, c.readChatCompletionStreamUpstreamError(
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

	// 6. 流对象取得正文所有权，并启动单一后台解析协程。
	stream := &ChatCompletionStream{
		body:         response.Body,
		reader:       bufio.NewReaderSize(response.Body, chatCompletionStreamReaderBytes),
		ctx:          streamContext,
		cancel:       cancel,
		idleTimeout:  c.streamIdleTimeout,
		results:      make(chan chatCompletionStreamResult),
		idleActivity: make(chan struct{}, 1),
		idleStop:     make(chan struct{}),
	}
	go stream.watchIdleTimeout()
	go stream.readEvents()
	return stream, nil
}

// readChatCompletionStreamUpstreamError 在受限时长内读取并分类非成功响应。
func (c *Client) readChatCompletionStreamUpstreamError(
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
			return classifyChatCompletionStreamRequestError(
				parentContext,
				streamContext,
				parentContext.Err(),
			)
		}
		return upstreamErr
	case <-parentContext.Done():
		contextErr := parentContext.Err()
		closeResponse()
		return classifyChatCompletionStreamRequestError(
			parentContext,
			streamContext,
			contextErr,
		)
	case <-streamContext.Done():
		contextErr := streamContext.Err()
		closeResponse()
		return classifyChatCompletionStreamContextError(contextErr)
	case <-errorBodyTimer.C:
		closeResponse()
		return &Error{Kind: ErrTimeout}
	}
}

// Next 等待并返回下一个完整 SSE 事件。
func (s *ChatCompletionStream) Next() (ChatCompletionStreamEvent, error) {
	// 1. 导出的流对象串行化消费，避免并发 Next 打乱事件和终止状态。
	s.nextMu.Lock()
	defer s.nextMu.Unlock()
	// 2. `[DONE]` 已交付后不再读取上游或重复终止标记。
	if s.completed {
		return ChatCompletionStreamEvent{}, io.EOF
	}
	if s.ctx.Err() != nil {
		contextErr := s.streamContextError()
		_ = s.Close()
		return ChatCompletionStreamEvent{}, contextErr
	}

	// 3. 事件空闲时限由读取监视器从上一个完整事件开始独立计算。
	select {
	case <-s.ctx.Done():
		// 最大时长、空闲时限或下游取消都必须主动关闭正文。
		contextErr := s.streamContextError()
		_ = s.Close()
		return ChatCompletionStreamEvent{}, contextErr
	case result, ok := <-s.results:
		// 上下文与结果同时就绪时严格优先截止或取消边界。
		if s.ctx.Err() != nil {
			contextErr := s.streamContextError()
			_ = s.Close()
			return ChatCompletionStreamEvent{}, contextErr
		}
		if !ok {
			// 读取协程没有结果退出只可能来自上下文结束或异常流终止。
			if s.ctx.Err() != nil {
				return ChatCompletionStreamEvent{}, s.streamContextError()
			}
			return ChatCompletionStreamEvent{}, &Error{Kind: ErrInvalidResponse}
		}
		if result.err != nil {
			// 读取失败后流不可继续，立即释放正文和上下文。
			classifiedErr := s.classifyReadError(result.err)
			_ = s.Close()
			return ChatCompletionStreamEvent{}, classifiedErr
		}
		if result.event.Done {
			s.completed = true
		}
		return result.event, nil
	}
}

// Close 幂等取消上游请求并关闭响应正文。
func (s *ChatCompletionStream) Close() error {
	// 先停止空闲监视器，再取消请求上下文并关闭正文。
	s.closeOnce.Do(func() {
		s.stopIdleWatchdog()
		s.cancel()
		s.closeErr = s.body.Close()
	})
	return s.closeErr
}

// readEvents 在单一后台协程中解析事件并通过无缓冲通道施加背压。
func (s *ChatCompletionStream) readEvents() {
	// 退出时关闭结果通道，让等待方能够识别异常终止。
	defer close(s.results)
	for {
		// 1. 从正文读取一个完整且已校验的 SSE 事件。
		event, err := readChatCompletionStreamEvent(s.reader)
		// 2. 完整普通事件重置空闲时限；终止或错误停止监视器。
		if err != nil || event.Done {
			s.stopIdleWatchdog()
		} else {
			s.signalIdleActivity()
		}
		// 上下文结束后不再交付已经排队或刚解析出的事件。
		if s.ctx.Err() != nil {
			return
		}
		result := chatCompletionStreamResult{event: event, err: err}
		// 3. 无缓冲交付只允许预解析一个事件，并在取消时解除发送阻塞。
		select {
		case s.results <- result:
		case <-s.ctx.Done():
			return
		}
		// 4. 错误或 `[DONE]` 都是读取协程的终止条件。
		if err != nil || event.Done {
			return
		}
	}
}

// watchIdleTimeout 从流打开和每个完整事件开始计算独立空闲时限。
func (s *ChatCompletionStream) watchIdleTimeout() {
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
func (s *ChatCompletionStream) signalIdleActivity() {
	// 容量一通道会合并突发信号；监视器消费时刻不会早于最后已排队活动。
	select {
	case s.idleActivity <- struct{}{}:
	default:
	}
}

// stopIdleWatchdog 幂等停止事件空闲监视器。
func (s *ChatCompletionStream) stopIdleWatchdog() {
	// 关闭通道可以同时唤醒等待计时器和活动信号的监视器。
	s.idleStopOnce.Do(func() {
		close(s.idleStop)
	})
}

// streamContextError 返回当前流上下文对应的稳定终止分类。
func (s *ChatCompletionStream) streamContextError() error {
	// 事件空闲到期使用取消上下文实现，因此必须优先于 context.Canceled 判断。
	if s.idleTimedOut.Load() {
		return &Error{Kind: ErrTimeout}
	}
	return classifyChatCompletionStreamContextError(s.ctx.Err())
}

// classifyReadError 把流正文读取结果转换为稳定错误分类。
func (s *ChatCompletionStream) classifyReadError(err error) error {
	// 上下文状态优先于底层连接错误，避免把超时或下游取消误报为上游异常。
	if s.ctx.Err() != nil {
		return s.streamContextError()
	}
	switch {
	case errors.Is(err, errInvalidChatCompletionStreamEvent),
		errors.Is(err, errChatCompletionStreamEventTooLarge),
		errors.Is(err, errChatCompletionStreamEnded):
		return &Error{Kind: ErrInvalidResponse}
	case isTimeout(s.ctx, err):
		return &Error{Kind: ErrTimeout}
	default:
		return &Error{Kind: ErrUnavailable}
	}
}

// classifyChatCompletionStreamRequestError 分类打开流阶段的网络、超时和取消错误。
func classifyChatCompletionStreamRequestError(
	parentContext context.Context,
	streamContext context.Context,
	err error,
) error {
	// 下游主动取消需要原样返回，HTTP 层会静默结束而不是尝试写故障响应。
	if errors.Is(parentContext.Err(), context.Canceled) {
		return context.Canceled
	}
	// 调用方截止、流最大时长和响应头网络超时统一映射为上游超时。
	if errors.Is(parentContext.Err(), context.DeadlineExceeded) ||
		errors.Is(streamContext.Err(), context.DeadlineExceeded) ||
		isTimeout(streamContext, err) {
		return &Error{Kind: ErrTimeout}
	}
	return &Error{Kind: ErrUnavailable}
}

// classifyChatCompletionStreamContextError 分类流生命周期上下文结束原因。
func classifyChatCompletionStreamContextError(err error) error {
	// 截止时间是可向调用方映射的上游超时，主动取消由 HTTP 层静默处理。
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: ErrTimeout}
	}
	return context.Canceled
}

// readChatCompletionStreamEvent 读取并校验一个完整 SSE 事件。
func readChatCompletionStreamEvent(reader *bufio.Reader) (ChatCompletionStreamEvent, error) {
	// 外层循环跳过不携带任何字段的纯空事件。
	for {
		// rawEvent 保存原始事件字节，dataLines 保存按 SSE 规则规范化的负载行。
		rawEvent := make([]byte, 0, 512)
		dataLines := make([][]byte, 0, 1)
		hasFields := false

		for {
			// 1. 按剩余事件容量读取一行，防止超长单行或多行累计突破上限。
			line, err := readChatCompletionStreamLine(
				reader,
				maxChatCompletionStreamEventBytes-len(rawEvent),
			)
			if err != nil {
				if errors.Is(err, errChatCompletionStreamEventTooLarge) {
					return ChatCompletionStreamEvent{}, err
				}
				// SSE 事件必须由空行完成；任何 EOF 都不能替代 `[DONE]`。
				if errors.Is(err, io.EOF) {
					return ChatCompletionStreamEvent{}, errChatCompletionStreamEnded
				}
				return ChatCompletionStreamEvent{}, err
			}
			rawEvent = append(rawEvent, line...)
			lineContent := trimChatCompletionStreamLineEnding(line)

			// 2. 空行结束当前事件；纯空事件不交付给下游。
			if len(lineContent) == 0 {
				if !hasFields {
					break
				}
				return validateChatCompletionStreamEvent(rawEvent, dataLines)
			}
			hasFields = true

			// 3. 注释行和未知 SSE 字段保持在原始事件中，只有 data 字段参与协议校验。
			if lineContent[0] == ':' {
				continue
			}
			fieldName, fieldValue := splitChatCompletionStreamField(lineContent)
			if fieldName == "data" {
				// 复制当前行负载，避免后续读取复用底层缓冲。
				dataLines = append(dataLines, bytes.Clone(fieldValue))
			}
		}
	}
}

// readChatCompletionStreamLine 在事件剩余上限内读取一整行。
func readChatCompletionStreamLine(reader *bufio.Reader, remaining int) ([]byte, error) {
	// line 跨越 bufio 内部缓冲区时累计多个片段。
	line := make([]byte, 0, min(remaining, chatCompletionStreamReaderBytes))
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > remaining {
			return nil, errChatCompletionStreamEventTooLarge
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

// trimChatCompletionStreamLineEnding 去除单行的 LF 或 CRLF 终止符。
func trimChatCompletionStreamLineEnding(line []byte) []byte {
	// 先去除 LF，再去除可选 CR，其他原始字节保持不变。
	line = bytes.TrimSuffix(line, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	return line
}

// splitChatCompletionStreamField 按 SSE 规则拆分字段名和可选值。
func splitChatCompletionStreamField(line []byte) (string, []byte) {
	// 没有冒号的行只有字段名，值为空。
	colonIndex := bytes.IndexByte(line, ':')
	if colonIndex < 0 {
		return string(line), nil
	}
	fieldName := string(line[:colonIndex])
	fieldValue := line[colonIndex+1:]
	// 冒号后的单个空格不属于字段值。
	if len(fieldValue) > 0 && fieldValue[0] == ' ' {
		fieldValue = fieldValue[1:]
	}
	return fieldName, fieldValue
}

// validateChatCompletionStreamEvent 校验数据负载并保留完整原始事件。
func validateChatCompletionStreamEvent(
	rawEvent []byte,
	dataLines [][]byte,
) (ChatCompletionStreamEvent, error) {
	// 1. 没有 data 的注释或控制事件可以作为 SSE 心跳透明转发。
	if len(dataLines) == 0 {
		return ChatCompletionStreamEvent{Bytes: rawEvent}, nil
	}
	// 2. 多个 data 行按照 SSE 规范使用换行拼接。
	payload := bytes.Join(dataLines, []byte{'\n'})
	if len(dataLines) == 1 && strings.TrimSpace(string(dataLines[0])) == "[DONE]" {
		return ChatCompletionStreamEvent{Bytes: rawEvent, Done: true}, nil
	}
	if len(bytes.TrimSpace(payload)) == 0 {
		return ChatCompletionStreamEvent{}, errInvalidChatCompletionStreamEvent
	}
	// 3. 普通数据事件必须是合法 chat.completion.chunk。
	if err := validateChatCompletionStreamChunk(payload); err != nil {
		return ChatCompletionStreamEvent{}, errInvalidChatCompletionStreamEvent
	}
	return ChatCompletionStreamEvent{Bytes: rawEvent}, nil
}

// validateChatCompletionStreamChunk 校验官方流式块的最低结构。
func validateChatCompletionStreamChunk(payload []byte) error {
	// 1. 事件负载必须是无重复字段和尾随 JSON 的单个对象。
	fields, err := decodeJSONObjectFields(payload)
	if err != nil {
		return err
	}
	// 2. 核心身份字段必须存在且满足官方固定类型。
	id, idOK := requiredJSONString(fields, "id")
	object, objectOK := requiredJSONString(fields, "object")
	model, modelOK := requiredJSONString(fields, "model")
	if !idOK ||
		strings.TrimSpace(id) == "" ||
		!objectOK ||
		object != "chat.completion.chunk" ||
		!modelOK ||
		strings.TrimSpace(model) == "" {
		return errInvalidChatCompletionStreamEvent
	}
	// 3. created 必须是非负整数。
	rawCreated, createdExists := fields["created"]
	var created int64
	if !createdExists || json.Unmarshal(rawCreated, &created) != nil || created < 0 {
		return errInvalidChatCompletionStreamEvent
	}
	// 4. choices 必须是数组，但 include_usage 最终块允许空数组。
	rawChoices, choicesExist := fields["choices"]
	if !choicesExist || len(bytes.TrimSpace(rawChoices)) == 0 ||
		bytes.TrimSpace(rawChoices)[0] != '[' {
		return errInvalidChatCompletionStreamEvent
	}
	var choices []json.RawMessage
	if err := json.Unmarshal(rawChoices, &choices); err != nil {
		return errInvalidChatCompletionStreamEvent
	}
	return nil
}

// stopTimer 安全停止计时器并在必要时排空已触发信号。
func stopTimer(timer *time.Timer) {
	// Next 只有一个接收方，停止失败时非阻塞排空即可。
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}
