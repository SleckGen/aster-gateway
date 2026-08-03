package openai

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

// TestCreateChatCompletionStreamSendsOfficialRequest 验证流式请求隔离和完整事件读取。
func TestCreateChatCompletionStreamSendsOfficialRequest(t *testing.T) {
	// Arrange：模拟官方 TLS 端点并记录唯一调用。
	providerCredential := "test-provider-stream-key"
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer "+providerCredential ||
			r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "text/event-stream" ||
			r.Header.Get("Accept-Encoding") != "identity" ||
			r.Header.Get("User-Agent") != "aster-gateway/test" {
			t.Errorf("unexpected headers: %+v", r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		for _, expected := range []string{
			`"stream":true`,
			`"include_usage":true`,
			`"future_big_integer":9007199254740993`,
		} {
			if !strings.Contains(string(body), expected) {
				t.Errorf("upstream body lost %s: %s", expected, body)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, validStreamChunk("hello"))
		_, _ = io.WriteString(w, validStreamUsageChunk())
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)
	client := newChatCompletionStreamTestClient(
		t,
		upstream.Client(),
		time.Second,
		time.Minute,
	)
	request := parseChatCompletionStreamTestRequest(t)

	// Act：打开上游并依次读取普通块、用量块和终止事件。
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		resolvedChannel(upstream.URL+"/v1", providerCredential),
		request,
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()
	first, firstErr := stream.Next()
	usage, usageErr := stream.Next()
	done, doneErr := stream.Next()
	_, eofErr := stream.Next()

	// Assert：每个事件只交付一次，空 choices 用量块合法且流正常结束。
	if firstErr != nil || usageErr != nil || doneErr != nil {
		t.Fatalf("Next() errors = %v, %v, %v", firstErr, usageErr, doneErr)
	}
	if !strings.Contains(string(first.Bytes), `"content":"hello"`) ||
		!strings.Contains(string(usage.Bytes), `"choices":[]`) ||
		!strings.Contains(string(usage.Bytes), `"future_tokens":1`) ||
		!done.Done ||
		!errors.Is(eofErr, io.EOF) ||
		calls.Load() != 1 {
		t.Fatalf(
			"events = %q, %q, %q, eof = %v, calls = %d",
			first.Bytes,
			usage.Bytes,
			done.Bytes,
			eofErr,
			calls.Load(),
		)
	}
}

// TestChatCompletionStreamFramesFragmentedEvents 验证任意底层分片不会拆散 SSE 事件。
func TestChatCompletionStreamFramesFragmentedEvents(t *testing.T) {
	// Arrange：使用单字节读取器模拟在字段、JSON 和 CRLF 任意位置分片。
	streamBody := "" +
		": keep-alive\r\n\r\n" +
		"event: message\r\n" +
		"data: {\"id\":\"chatcmpl-fragment\",\r\n" +
		"data: \"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\r\n\r\n" +
		"data: [DONE]\r\n\r\n" +
		validStreamChunk("ignored")
	body := io.NopCloser(iotest.OneByteReader(strings.NewReader(streamBody)))
	client := newChatCompletionStreamTestClient(
		t,
		staticStreamResponseDoer(body, "text/event-stream"),
		time.Second,
		time.Minute,
	)
	request := parseChatCompletionStreamTestRequest(t)
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
		request,
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()

	// Act：读取注释心跳、多行数据事件和终止事件。
	heartbeat, heartbeatErr := stream.Next()
	chunk, chunkErr := stream.Next()
	done, doneErr := stream.Next()
	_, eofErr := stream.Next()

	// Assert：原始 CRLF 和控制字段保留，多行 data 合并后完成协议校验。
	if heartbeatErr != nil || chunkErr != nil || doneErr != nil {
		t.Fatalf("Next() errors = %v, %v, %v", heartbeatErr, chunkErr, doneErr)
	}
	if string(heartbeat.Bytes) != ": keep-alive\r\n\r\n" ||
		!strings.Contains(string(chunk.Bytes), "event: message\r\n") ||
		!strings.Contains(string(chunk.Bytes), `"content":"ok"`) ||
		!done.Done ||
		!errors.Is(eofErr, io.EOF) ||
		strings.Contains(string(done.Bytes), "ignored") {
		t.Fatalf(
			"events = %q, %q, %q, eof = %v",
			heartbeat.Bytes,
			chunk.Bytes,
			done.Bytes,
			eofErr,
		)
	}
}

// TestCreateChatCompletionStreamRejectsInvalidSuccess 验证媒体类型和事件协议边界。
func TestCreateChatCompletionStreamRejectsInvalidSuccess(t *testing.T) {
	// request 是全部子测试复用的合法流式请求。
	request := parseChatCompletionStreamTestRequest(t)

	// Act / Assert：错误成功媒体类型必须在返回流对象前拒绝。
	invalidMediaClient := newChatCompletionStreamTestClient(
		t,
		staticStreamResponseDoer(io.NopCloser(strings.NewReader(`{}`)), "application/json"),
		time.Second,
		time.Minute,
	)
	_, err := invalidMediaClient.CreateChatCompletionStream(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
		request,
	)
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("invalid media type error = %v", err)
	}

	// invalidEvents 描述能够打开响应但首事件或终止契约不合法的正文。
	invalidEvents := map[string]string{
		"malformed JSON":  "data: {not-json}\n\n",
		"wrong object":    "data: {\"id\":\"x\",\"object\":\"response.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[]}\n\n",
		"missing id":      "data: {\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[]}\n\n",
		"invalid created": "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"created\":\"1\",\"model\":\"m\",\"choices\":[]}\n\n",
		"invalid choices": "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":null}\n\n",
		"empty data":      "data:\n\n",
		"clean EOF":       "",
		"partial event":   "data: {\"id\":\"x\"}",
	}
	for name, responseBody := range invalidEvents {
		t.Run(name, func(t *testing.T) {
			client := newChatCompletionStreamTestClient(
				t,
				staticStreamResponseDoer(
					io.NopCloser(strings.NewReader(responseBody)),
					"text/event-stream",
				),
				time.Second,
				time.Minute,
			)
			stream, err := client.CreateChatCompletionStream(
				context.Background(),
				resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
				request,
			)
			if err != nil {
				t.Fatalf("CreateChatCompletionStream() error = %v", err)
			}
			defer stream.Close()
			_, err = stream.Next()
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("Next() error = %v", err)
			}
		})
	}
}

// TestCreateChatCompletionStreamClassifiesStatusAndBoundsErrorBody 验证非成功响应不会无限等待。
func TestCreateChatCompletionStreamClassifiesStatusAndBoundsErrorBody(t *testing.T) {
	// request 是全部状态测试复用的合法流式请求。
	request := parseChatCompletionStreamTestRequest(t)
	statusTests := []struct {
		// status 是模拟上游 HTTP 状态。
		status int
		// expected 是期望稳定错误分类。
		expected error
	}{
		{status: http.StatusBadRequest, expected: ErrInvalidResponse},
		{status: http.StatusUnauthorized, expected: ErrAuthentication},
		{status: http.StatusTooManyRequests, expected: ErrRateLimited},
		{status: http.StatusInternalServerError, expected: ErrUnavailable},
	}

	// 逐项验证有限错误正文沿用现有安全状态分类。
	for _, test := range statusTests {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			doer := doerFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: test.status,
					Header:     make(http.Header),
					Body: io.NopCloser(strings.NewReader(
						`{"error":{"message":"private","type":"test","code":"test"}}`,
					)),
				}, nil
			})
			client := newChatCompletionStreamTestClient(t, doer, time.Second, time.Minute)
			_, err := client.CreateChatCompletionStream(
				context.Background(),
				resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
				request,
			)
			if !errors.Is(err, test.expected) || strings.Contains(err.Error(), "private") {
				t.Fatalf("CreateChatCompletionStream() error = %v", err)
			}
		})
	}

	// Arrange：错误状态已经返回，但正文永远不产生字节。
	reader, writer := io.Pipe()
	t.Cleanup(func() {
		_ = writer.Close()
	})
	stalledDoer := doerFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     make(http.Header),
			Body:       reader,
		}, nil
	})
	stalledClient := newChatCompletionStreamTestClient(
		t,
		stalledDoer,
		30*time.Millisecond,
		time.Second,
	)

	// Act：读取错误正文达到空闲时限。
	_, err := stalledClient.CreateChatCompletionStream(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
		request,
	)

	// Assert：网关返回超时，而不是保留 429 并永久占用连接。
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("stalled error body result = %v", err)
	}
}

// TestChatCompletionStreamRequiresDone 验证合法数据之后的干净 EOF 仍是截断响应。
func TestChatCompletionStreamRequiresDone(t *testing.T) {
	// Arrange：上游只发送一个合法块后结束，不发送 `[DONE]`。
	client := newChatCompletionStreamTestClient(
		t,
		staticStreamResponseDoer(
			io.NopCloser(strings.NewReader(validStreamChunk("partial"))),
			"text/event-stream",
		),
		time.Second,
		time.Minute,
	)
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
		parseChatCompletionStreamTestRequest(t),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()

	// Act：首块成功，下一次读取遇到未正常终止的 EOF。
	first, firstErr := stream.Next()
	_, terminalErr := stream.Next()

	// Assert：已交付块保持有效，终止错误归类为无效上游响应。
	if firstErr != nil ||
		!strings.Contains(string(first.Bytes), `"content":"partial"`) ||
		!errors.Is(terminalErr, ErrInvalidResponse) {
		t.Fatalf("first = %q, firstErr = %v, terminalErr = %v", first.Bytes, firstErr, terminalErr)
	}
}

// TestChatCompletionStreamRejectsOversizedEvent 验证单事件内存硬上限。
func TestChatCompletionStreamRejectsOversizedEvent(t *testing.T) {
	// Arrange：事件正文超过上限，且不依赖 JSON 校验即可被拒绝。
	oversized := "data: " + strings.Repeat("x", maxChatCompletionStreamEventBytes) + "\n\n"
	reader := bufio.NewReaderSize(strings.NewReader(oversized), chatCompletionStreamReaderBytes)

	// Act：直接读取单个事件。
	_, err := readChatCompletionStreamEvent(reader)

	// Assert：错误精确命中事件大小分类。
	if !errors.Is(err, errChatCompletionStreamEventTooLarge) {
		t.Fatalf("readChatCompletionStreamEvent() error = %v", err)
	}
}

// TestChatCompletionStreamIdleTimeoutAndCancellation 验证静默流和下游取消都会关闭读取。
func TestChatCompletionStreamIdleTimeoutAndCancellation(t *testing.T) {
	// tests 描述终止方式和期望错误分类。
	tests := []struct {
		// name 是子测试名称。
		name string
		// cancelParent 表示是否主动取消下游上下文。
		cancelParent bool
		// expected 是期望可通过 errors.Is 匹配的错误。
		expected error
	}{
		{name: "idle timeout", expected: ErrTimeout},
		{name: "client cancellation", cancelParent: true, expected: context.Canceled},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Arrange：io.Pipe 模拟已经返回响应头但永远不产生事件的上游。
			reader, writer := io.Pipe()
			t.Cleanup(func() {
				_ = writer.Close()
			})
			client := newChatCompletionStreamTestClient(
				t,
				staticStreamResponseDoer(reader, "text/event-stream"),
				30*time.Millisecond,
				time.Second,
			)
			parentContext, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream, err := client.CreateChatCompletionStream(
				parentContext,
				resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
				parseChatCompletionStreamTestRequest(t),
			)
			if err != nil {
				t.Fatalf("CreateChatCompletionStream() error = %v", err)
			}
			defer stream.Close()
			if test.cancelParent {
				cancel()
			}

			// Act：等待空闲时限或父上下文取消。
			_, err = stream.Next()

			// Assert：两种生命周期原因保持可区分。
			if !errors.Is(err, test.expected) {
				t.Fatalf("Next() error = %v, want %v", err, test.expected)
			}
		})
	}
}

// TestChatCompletionStreamIdleTimeoutRunsBetweenNextCalls 验证空闲计时不依赖消费者再次调用 Next。
func TestChatCompletionStreamIdleTimeoutRunsBetweenNextCalls(t *testing.T) {
	// Arrange：上游先发送一个事件，等待超过空闲时限后再尝试发送第二个事件。
	reader, writer := io.Pipe()
	secondWriteResult := make(chan error, 1)
	go func() {
		if _, err := io.WriteString(writer, validStreamChunk("first")); err != nil {
			secondWriteResult <- err
			return
		}
		time.Sleep(80 * time.Millisecond)
		_, err := io.WriteString(writer, validStreamChunk("second"))
		secondWriteResult <- err
	}()
	t.Cleanup(func() {
		_ = writer.Close()
	})
	client := newChatCompletionStreamTestClient(
		t,
		staticStreamResponseDoer(reader, "text/event-stream"),
		30*time.Millisecond,
		time.Second,
	)
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
		parseChatCompletionStreamTestRequest(t),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()

	// Act：读取首事件后不再调用 Next，直接等待上游第二次写入结果。
	first, firstErr := stream.Next()
	var secondWriteErr error
	select {
	case secondWriteErr = <-secondWriteResult:
	case <-time.After(time.Second):
		t.Fatal("second upstream write did not finish")
	}
	_, terminalErr := stream.Next()

	// Assert：监视器已在两次 Next 之间关闭正文，第二次写入失败且流归类为超时。
	if firstErr != nil ||
		!strings.Contains(string(first.Bytes), `"content":"first"`) ||
		secondWriteErr == nil ||
		!errors.Is(terminalErr, ErrTimeout) {
		t.Fatalf(
			"first = %q, firstErr = %v, secondWriteErr = %v, terminalErr = %v",
			first.Bytes,
			firstErr,
			secondWriteErr,
			terminalErr,
		)
	}
}

// TestChatCompletionStreamMaxDurationStopsActiveHeartbeats 验证持续心跳也不能绕过流最大时长。
func TestChatCompletionStreamMaxDurationStopsActiveHeartbeats(t *testing.T) {
	// Arrange：上游在空闲超时内持续发送合法注释事件。
	reader, writer := io.Pipe()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			if _, err := io.WriteString(writer, ": keep-alive\n\n"); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		_ = writer.Close()
	})
	client := newChatCompletionStreamTestClient(
		t,
		staticStreamResponseDoer(reader, "text/event-stream"),
		50*time.Millisecond,
		150*time.Millisecond,
	)
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
		parseChatCompletionStreamTestRequest(t),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()

	// Act：持续消费心跳，直到整段流达到最大时长。
	events := 0
	for {
		_, err = stream.Next()
		if err != nil {
			break
		}
		events++
	}

	// Assert：至少收到一个心跳，最终仍以超时分类结束并关闭写端。
	if events == 0 || !errors.Is(err, ErrTimeout) {
		t.Fatalf("events = %d, error = %v", events, err)
	}
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("heartbeat writer did not stop")
	}
}

// TestCreateChatCompletionStreamBoundsEntireOpenStage 验证自定义执行器也受完整打开时限约束。
func TestCreateChatCompletionStreamBoundsEntireOpenStage(t *testing.T) {
	// Arrange：执行器模拟连接、请求上传或响应头阶段永久等待，只响应请求上下文取消。
	blockedDoer := doerFunc(func(request *http.Request) (*http.Response, error) {
		<-request.Context().Done()
		return nil, request.Context().Err()
	})
	client, err := NewClientWithOptions(ClientOptions{
		HTTPClient:        blockedDoer,
		StreamHTTPClient:  blockedDoer,
		UserAgent:         "aster-gateway/test",
		StreamOpenTimeout: 30 * time.Millisecond,
		StreamIdleTimeout: 200 * time.Millisecond,
		StreamMaxDuration: time.Second,
	})
	if err != nil {
		t.Fatalf("NewClientWithOptions() error = %v", err)
	}

	// Act：在仍然有效的父上下文中打开流，并记录返回耗时。
	started := time.Now()
	_, err = client.CreateChatCompletionStream(
		context.Background(),
		resolvedChannel("https://api.openai.example/v1", "test-provider-key"),
		parseChatCompletionStreamTestRequest(t),
	)
	elapsed := time.Since(started)

	// Assert：打开阶段先于流最大时长结束，并稳定分类为超时。
	if !errors.Is(err, ErrTimeout) || elapsed >= 500*time.Millisecond {
		t.Fatalf("error = %v, elapsed = %s", err, elapsed)
	}
}

// TestNewStreamingHTTPClientBoundsHeadersAndRejectsRedirect 验证生产流式执行器的打开阶段策略。
func TestNewStreamingHTTPClientBoundsHeadersAndRejectsRedirect(t *testing.T) {
	// Act / Assert：响应头等待超过配置时限会返回可识别网络超时。
	slowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(slowServer.Close)
	streamHTTPClient := NewStreamingHTTPClient(20 * time.Millisecond)
	// 本测试只验证响应头与重定向边界，显式替换拨号器以连接 httptest 本机服务；公网守卫由 netguard 专项测试覆盖。
	transport := streamHTTPClient.Transport.(*http.Transport)
	transport.DialContext = (&net.Dialer{Timeout: 20 * time.Millisecond}).DialContext
	request, err := http.NewRequest(http.MethodGet, slowServer.URL, nil)
	if err != nil {
		t.Fatalf("new slow request: %v", err)
	}
	_, err = streamHTTPClient.Do(request)
	if !isTimeout(context.Background(), err) {
		t.Fatalf("streaming header timeout error = %v", err)
	}

	// Arrange：重定向目标记录是否被访问。
	var redirectedCalls atomic.Int32
	redirectedServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectedCalls.Add(1)
	}))
	t.Cleanup(redirectedServer.Close)
	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectedServer.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirectServer.Close)
	redirectRequest, err := http.NewRequest(http.MethodGet, redirectServer.URL, nil)
	if err != nil {
		t.Fatalf("new redirect request: %v", err)
	}

	// Act：请求重定向端点。
	response, err := streamHTTPClient.Do(redirectRequest)
	if err != nil {
		t.Fatalf("streaming redirect request: %v", err)
	}
	defer response.Body.Close()

	// Assert：保留首个 307 响应且从不访问目标。
	if response.StatusCode != http.StatusTemporaryRedirect || redirectedCalls.Load() != 0 {
		t.Fatalf("status = %d, redirected calls = %d", response.StatusCode, redirectedCalls.Load())
	}
}

// newChatCompletionStreamTestClient 创建使用测试时限和执行器的适配器。
func newChatCompletionStreamTestClient(
	t *testing.T,
	doer HTTPDoer,
	idleTimeout time.Duration,
	maxDuration time.Duration,
) *Client {
	// 标记辅助函数并通过完整选项构造器覆盖流时限。
	t.Helper()
	client, err := NewClientWithOptions(ClientOptions{
		HTTPClient:        doer,
		StreamHTTPClient:  doer,
		UserAgent:         "aster-gateway/test",
		StreamOpenTimeout: time.Second,
		StreamIdleTimeout: idleTimeout,
		StreamMaxDuration: maxDuration,
	})
	if err != nil {
		t.Fatalf("NewClientWithOptions() error = %v", err)
	}
	return client
}

// parseChatCompletionStreamTestRequest 构造包含用量选项和扩展整数的合法请求。
func parseChatCompletionStreamTestRequest(t *testing.T) ChatCompletionRequest {
	// 标记辅助函数并复用真实请求解析器。
	t.Helper()
	request, err := ParseChatCompletionRequest([]byte(`{
		"model":"m",
		"messages":[{"role":"user","content":"hello"}],
		"stream":true,
		"stream_options":{"include_usage":true},
		"future_big_integer":9007199254740993
	}`))
	if err != nil {
		t.Fatalf("ParseChatCompletionRequest() error = %v", err)
	}
	return request
}

// staticStreamResponseDoer 返回固定 200 流正文和媒体类型。
func staticStreamResponseDoer(body io.ReadCloser, contentType string) HTTPDoer {
	// 每次调用构造独立响应头，正文所有权交给流对象。
	return doerFunc(func(*http.Request) (*http.Response, error) {
		header := make(http.Header)
		if contentType != "" {
			header.Set("Content-Type", contentType)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       body,
		}, nil
	})
}

// validStreamChunk 返回包含一个文本增量的合法 SSE 事件。
func validStreamChunk(content string) string {
	// 测试内容只使用受控 ASCII，不参与生产 JSON 构造。
	return `data: {"id":"chatcmpl-test","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"` +
		content +
		`"},"finish_reason":null}]}` + "\n\n"
}

// validStreamUsageChunk 返回 choices 为空且包含扩展明细的合法用量事件。
func validStreamUsageChunk() string {
	// 空 choices 是 include_usage 最终统计块的官方契约。
	return `data: {"id":"chatcmpl-test","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2,"future_tokens":1}}` + "\n\n"
}
