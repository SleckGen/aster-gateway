package gemini

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestStreamingClientCreateChatCompletionStream 验证 Gemini SSE 的请求与完整输出序列。
func TestStreamingClientCreateChatCompletionStream(t *testing.T) {
	// 1. 本地 TLS 上游核对端点、请求头和正文后发送两个累计响应事件。
	const credential = "test-streaming-api-key"
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(
		writer http.ResponseWriter,
		request *http.Request,
	) {
		calls.Add(1)
		wantPath := "/v1beta/models/gemini-2.5-flash:streamGenerateContent"
		if request.Method != http.MethodPost ||
			request.URL.Path != wantPath ||
			request.URL.Query().Get("alt") != "sse" ||
			len(request.URL.Query()) != 1 {
			t.Errorf("request = %s %s, want POST %s?alt=sse", request.Method, request.URL, wantPath)
		}
		if request.Header.Get("x-goog-api-key") != credential ||
			request.Header.Get("Content-Type") != "application/json" ||
			request.Header.Get("Accept") != "text/event-stream" ||
			request.Header.Get("Accept-Encoding") != "identity" ||
			request.Header.Get("User-Agent") != "aster-gateway/stream-test" {
			t.Errorf("unexpected protocol headers: %+v", request.Header)
		}
		if request.Header.Get("Cookie") != "" {
			t.Errorf("Cookie header leaked into streaming request")
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		if strings.Contains(string(body), credential) ||
			strings.Contains(string(body), `"model"`) ||
			strings.Contains(string(body), `"stream"`) ||
			strings.Contains(string(body), `"includeUsage"`) {
			t.Errorf("streaming metadata leaked into body: %s", body)
		}

		writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		writer.WriteHeader(http.StatusOK)
		streamClientTestWriteData(
			writer,
			`{"candidates":[{"content":{"parts":[{"text":"hel"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2},"modelVersion":"gemini-2.5-flash","responseId":"resp_stream"}`,
		)
		_, _ = io.WriteString(writer, ": keep-alive\r\n\r\n")
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		streamClientTestWriteData(
			writer,
			`{"candidates":[{"content":{"parts":[{"text":"lo"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"candidatesTokenCount":1,"totalTokenCount":3},"modelVersion":"gemini-2.5-flash","responseId":"resp_stream"}`,
		)
	}))
	t.Cleanup(server.Close)

	// 2. 调用方 Cookie Jar 与超时保持不变，流式克隆客户端自行清理传输策略。
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New() error = %v", err)
	}
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}
	jar.SetCookies(serverURL, []*http.Cookie{{
		Name:  "session",
		Value: "must-not-be-sent",
	}})
	httpClient := server.Client()
	httpClient.Timeout = 4 * time.Second
	httpClient.Jar = jar
	client := streamClientTestNewClient(
		t,
		httpClient,
		500*time.Millisecond,
		500*time.Millisecond,
		2*time.Second,
		func() time.Time {
			return time.Unix(12, 0)
		},
	)
	if httpClient.Timeout != 4*time.Second || httpClient.Jar != jar {
		t.Fatalf("constructor mutated caller-owned HTTP client")
	}

	// 3. EOF 触发最终用量块和唯一 `[DONE]`，所有帧按顺序交付。
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		clientTestResolvedChannel(server.URL+"/v1beta", credential),
		clientTestChatRequest(true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	events := streamClientTestCollectEvents(t, stream)
	wantFrames := []string{
		`data: {"id":"resp_stream","object":"chat.completion.chunk","created":12,"model":"gemini-2.5-flash","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"},"finish_reason":null}]}` + "\n\n",
		`data: {"id":"resp_stream","object":"chat.completion.chunk","created":12,"model":"gemini-2.5-flash","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}` + "\n\n",
		`data: {"id":"resp_stream","object":"chat.completion.chunk","created":12,"model":"gemini-2.5-flash","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		`data: {"id":"resp_stream","object":"chat.completion.chunk","created":12,"model":"gemini-2.5-flash","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}` + "\n\n",
		"data: [DONE]\n\n",
	}
	if len(events) != len(wantFrames) {
		t.Fatalf("event count = %d, want %d: %+v", len(events), len(wantFrames), events)
	}
	for index, event := range events {
		if string(event.Bytes) != wantFrames[index] {
			t.Errorf("event %d = %q, want %q", index, event.Bytes, wantFrames[index])
		}
		if event.Done != (index == len(events)-1) {
			t.Errorf("event %d Done = %t", index, event.Done)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
}

// TestStreamingClientHandlesPromptBlockAtEOF 验证无候选 prompt block 是合法终态。
func TestStreamingClientHandlesPromptBlockAtEOF(t *testing.T) {
	// 1. 上游只发送 promptFeedback 和省略候选计数的用量，然后正常 EOF。
	server := httptest.NewTLSServer(http.HandlerFunc(func(
		writer http.ResponseWriter,
		_ *http.Request,
	) {
		writer.Header().Set("Content-Type", "text/event-stream")
		streamClientTestWriteData(
			writer,
			`{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":3,"totalTokenCount":3},"modelVersion":"gemini-2.5-flash","responseId":"resp_blocked"}`,
		)
	}))
	t.Cleanup(server.Close)
	client := streamClientTestNewClient(
		t,
		server.Client(),
		500*time.Millisecond,
		500*time.Millisecond,
		2*time.Second,
		func() time.Time {
			return time.Unix(14, 0)
		},
	)

	// 2. 客户端交付 content_filter、零候选令牌用量和结束标记。
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
		clientTestChatRequest(true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	events := streamClientTestCollectEvents(t, stream)
	if len(events) != 3 ||
		!strings.Contains(string(events[0].Bytes), `"finish_reason":"content_filter"`) ||
		!strings.Contains(string(events[1].Bytes), `"completion_tokens":0`) ||
		!events[2].Done {
		t.Fatalf("prompt block events = %+v", events)
	}
}

// TestStreamingClientRejectsProtocolViolations 验证媒体类型、SSE 和终态协议错误。
func TestStreamingClientRejectsProtocolViolations(t *testing.T) {
	// 1. cases 声明打开后允许成功交付的帧数和最终错误。
	cases := []struct {
		// name 是子测试名称。
		name string
		// contentType 是上游响应媒体类型。
		contentType string
		// writeBody 生成非法或不完整的 SSE 正文。
		writeBody func(http.ResponseWriter)
		// successfulEvents 是错误前可以正常读取的输出数。
		successfulEvents int
		// openError 表示错误应在打开流时发生。
		openError bool
	}{
		{
			name:        "wrong media type",
			contentType: "application/json",
			writeBody: func(writer http.ResponseWriter) {
				_, _ = io.WriteString(writer, `{}`)
			},
			openError: true,
		},
		{
			name:        "duplicate JSON field",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				streamClientTestWriteData(
					writer,
					`{"responseId":"a","responseId":"b","modelVersion":"gemini-2.5-flash"}`,
				)
			},
		},
		{
			name:        "upstream done marker",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				streamClientTestWriteData(writer, `[DONE]`)
			},
		},
		{
			name:        "oversized event",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				_, _ = io.WriteString(
					writer,
					"data: "+strings.Repeat("x", maxGeminiStreamEventBytes)+"\n\n",
				)
			},
		},
		{
			name:        "incomplete frame",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				_, _ = io.WriteString(writer, `data: {"responseId":"unfinished"}`)
			},
		},
		{
			name:        "early EOF without terminal state",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				streamClientTestWriteData(
					writer,
					`{"candidates":[{"content":{"parts":[{"text":"partial"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-flash","responseId":"resp_early"}`,
				)
			},
			successfulEvents: 1,
		},
		{
			name:        "content after terminal state",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				streamClientTestWriteData(
					writer,
					`{"candidates":[{"finishReason":"STOP","index":0}],"modelVersion":"gemini-2.5-flash","responseId":"resp_terminal"}`,
				)
				streamClientTestWriteData(
					writer,
					`{"candidates":[{"content":{"parts":[{"text":"late"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-flash","responseId":"resp_terminal"}`,
				)
			},
			successfulEvents: 1,
		},
	}

	// 2. 每个错误响应只发起一次网络调用，并返回 invalid_response。
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(
				writer http.ResponseWriter,
				_ *http.Request,
			) {
				calls.Add(1)
				writer.Header().Set("Content-Type", test.contentType)
				test.writeBody(writer)
			}))
			t.Cleanup(server.Close)
			client := streamClientTestNewClient(
				t,
				server.Client(),
				500*time.Millisecond,
				500*time.Millisecond,
				2*time.Second,
				time.Now,
			)
			stream, err := client.CreateChatCompletionStream(
				context.Background(),
				clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
				clientTestChatRequest(true),
			)
			if test.openError {
				if stream != nil || !errors.Is(err, ErrInvalidResponse) {
					t.Fatalf("open = %+v, %v, want nil ErrInvalidResponse", stream, err)
				}
			} else {
				if err != nil {
					t.Fatalf("CreateChatCompletionStream() error = %v", err)
				}
				defer stream.Close()
				for index := 0; index < test.successfulEvents; index++ {
					if _, nextErr := stream.Next(); nextErr != nil {
						t.Fatalf("Next(%d) error = %v", index, nextErr)
					}
				}
				if _, nextErr := stream.Next(); !errors.Is(nextErr, ErrInvalidResponse) {
					t.Fatalf("Next(error) = %v, want ErrInvalidResponse", nextErr)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls.Load())
			}
		})
	}
}

// TestStreamingClientEnforcesLifecycleTimeouts 验证打开、事件空闲和总时长边界。
func TestStreamingClientEnforcesLifecycleTimeouts(t *testing.T) {
	// 1. 打开超时必须取消尚未返回响应头的唯一请求。
	t.Run("open timeout", func(t *testing.T) {
		releaseHandler := make(chan struct{})
		server := httptest.NewTLSServer(http.HandlerFunc(func(
			_ http.ResponseWriter,
			_ *http.Request,
		) {
			<-releaseHandler
		}))
		t.Cleanup(server.Close)
		defer close(releaseHandler)
		client := streamClientTestNewClient(
			t,
			server.Client(),
			40*time.Millisecond,
			200*time.Millisecond,
			time.Second,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
			clientTestChatRequest(true),
		)
		if stream != nil || !errors.Is(err, ErrTimeout) {
			t.Fatalf("open = %+v, %v, want nil ErrTimeout", stream, err)
		}
	})

	// 2. 已收到 SSE 响应头但没有事件时，Next 必须在空闲时限内结束。
	t.Run("idle timeout", func(t *testing.T) {
		requestCanceled := make(chan struct{})
		server := httptest.NewTLSServer(http.HandlerFunc(func(
			writer http.ResponseWriter,
			request *http.Request,
		) {
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			writer.(http.Flusher).Flush()
			<-request.Context().Done()
			close(requestCanceled)
		}))
		t.Cleanup(server.Close)
		client := streamClientTestNewClient(
			t,
			server.Client(),
			500*time.Millisecond,
			40*time.Millisecond,
			time.Second,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
			clientTestChatRequest(true),
		)
		if err != nil {
			t.Fatalf("CreateChatCompletionStream() error = %v", err)
		}
		defer stream.Close()
		if _, err := stream.Next(); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Next() error = %v, want ErrTimeout", err)
		}
		streamClientTestWaitSignal(t, requestCanceled, "idle request cancellation")
	})

	// 3. 注释心跳刷新空闲时限，但不能绕过完整流最大时长。
	t.Run("maximum duration", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(
			writer http.ResponseWriter,
			request *http.Request,
		) {
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			writer.(http.Flusher).Flush()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					_, _ = io.WriteString(writer, ": ping\n\n")
					writer.(http.Flusher).Flush()
				case <-request.Context().Done():
					return
				}
			}
		}))
		t.Cleanup(server.Close)
		client := streamClientTestNewClient(
			t,
			server.Client(),
			200*time.Millisecond,
			100*time.Millisecond,
			300*time.Millisecond,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
			clientTestChatRequest(true),
		)
		if err != nil {
			t.Fatalf("CreateChatCompletionStream() error = %v", err)
		}
		defer stream.Close()
		if _, err := stream.Next(); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Next() error = %v, want ErrTimeout", err)
		}
	})
}

// TestStreamingClientPropagatesCancellation 验证调用方取消会中断正文读取和上游请求。
func TestStreamingClientPropagatesCancellation(t *testing.T) {
	// 1. 上游先交付响应头，再等待请求上下文被客户端取消。
	requestCanceled := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(
		writer http.ResponseWriter,
		request *http.Request,
	) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
		close(requestCanceled)
	}))
	t.Cleanup(server.Close)
	client := streamClientTestNewClient(
		t,
		server.Client(),
		500*time.Millisecond,
		500*time.Millisecond,
		2*time.Second,
		time.Now,
	)
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := client.CreateChatCompletionStream(
		ctx,
		clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
		clientTestChatRequest(true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	defer stream.Close()

	// 2. 主动取消必须原样返回 context.Canceled，并让服务端观察连接终止。
	cancel()
	if _, err := stream.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() error = %v, want context.Canceled", err)
	}
	streamClientTestWaitSignal(t, requestCanceled, "caller request cancellation")
}

// TestStreamingClientHandlesSafeErrorResponses 验证错误状态、诊断脱敏和正文读取时限。
func TestStreamingClientHandlesSafeErrorResponses(t *testing.T) {
	// 1. 速率限制只保留合法机器诊断，不泄露 message 或 API Key。
	t.Run("safe diagnostics", func(t *testing.T) {
		const (
			credential    = "test-streaming-api-key"
			secretMessage = "private streaming message"
		)
		var calls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(
			writer http.ResponseWriter,
			_ *http.Request,
		) {
			calls.Add(1)
			writer.Header().Set("x-goog-request-id", "stream_request-1")
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(
				writer,
				`{"error":{"code":429,"message":"`+
					secretMessage+
					`","status":"RESOURCE_EXHAUSTED"}}`,
			)
		}))
		t.Cleanup(server.Close)
		client := streamClientTestNewClient(
			t,
			server.Client(),
			500*time.Millisecond,
			500*time.Millisecond,
			2*time.Second,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			clientTestResolvedChannel(server.URL, credential),
			clientTestChatRequest(true),
		)
		if stream != nil || !errors.Is(err, ErrRateLimited) {
			t.Fatalf("open = %+v, %v, want nil ErrRateLimited", stream, err)
		}
		if strings.Contains(err.Error(), secretMessage) ||
			strings.Contains(err.Error(), credential) {
			t.Fatalf("error leaked sensitive value: %v", err)
		}
		var upstreamErr *Error
		if !errors.As(err, &upstreamErr) ||
			upstreamErr.RequestID != "stream_request-1" ||
			upstreamErr.RPCStatus != "RESOURCE_EXHAUSTED" {
			t.Fatalf("safe diagnostics = %+v", upstreamErr)
		}
		if calls.Load() != 1 {
			t.Fatalf("upstream calls = %d, want 1", calls.Load())
		}
	})

	// 2. 已收到错误状态但正文长期不结束时受事件空闲时限约束。
	t.Run("stalled body", func(t *testing.T) {
		requestCanceled := make(chan struct{})
		server := httptest.NewTLSServer(http.HandlerFunc(func(
			writer http.ResponseWriter,
			request *http.Request,
		) {
			writer.WriteHeader(http.StatusTooManyRequests)
			writer.(http.Flusher).Flush()
			<-request.Context().Done()
			close(requestCanceled)
		}))
		t.Cleanup(server.Close)
		client := streamClientTestNewClient(
			t,
			server.Client(),
			500*time.Millisecond,
			40*time.Millisecond,
			time.Second,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
			clientTestChatRequest(true),
		)
		if stream != nil || !errors.Is(err, ErrTimeout) {
			t.Fatalf("open = %+v, %v, want nil ErrTimeout", stream, err)
		}
		streamClientTestWaitSignal(t, requestCanceled, "error body cancellation")
	})
}

// TestStreamingClientRejectsRedirects 验证流式客户端不会向重定向目标转发凭据。
func TestStreamingClientRejectsRedirects(t *testing.T) {
	// 1. 同一 TLS 服务内的目标路径记录任何被跟随的重定向。
	var sourceCalls atomic.Int32
	var targetCalls atomic.Int32
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(
		writer http.ResponseWriter,
		request *http.Request,
	) {
		if request.URL.Path == "/target" {
			targetCalls.Add(1)
			writer.Header().Set("Content-Type", "text/event-stream")
			return
		}
		sourceCalls.Add(1)
		http.Redirect(
			writer,
			request,
			server.URL+"/target",
			http.StatusTemporaryRedirect,
		)
	}))
	t.Cleanup(server.Close)
	httpClient := server.Client()
	httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return nil
	}
	client := streamClientTestNewClient(
		t,
		httpClient,
		500*time.Millisecond,
		500*time.Millisecond,
		2*time.Second,
		time.Now,
	)

	// 2. 首个 307 作为无效响应返回，目标路径保持零调用。
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
		clientTestChatRequest(true),
	)
	if stream != nil || !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("open = %+v, %v, want nil ErrInvalidResponse", stream, err)
	}
	if sourceCalls.Load() != 1 || targetCalls.Load() != 0 {
		t.Fatalf(
			"redirect calls = source %d, target %d",
			sourceCalls.Load(),
			targetCalls.Load(),
		)
	}
}

// TestStreamingClientRejectsInvalidLocalInput 验证构造参数和非流式请求不会触发网络发送。
func TestStreamingClientRejectsInvalidLocalInput(t *testing.T) {
	// 1. 非流式请求在转换或发送前被公开入口拒绝。
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(
		http.ResponseWriter,
		*http.Request,
	) {
		calls.Add(1)
	}))
	t.Cleanup(server.Close)
	client, err := NewStreamingClient(server.Client(), "aster-gateway/stream-test")
	if err != nil {
		t.Fatalf("NewStreamingClient() error = %v", err)
	}
	request := clientTestChatRequest(false)
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		clientTestResolvedChannel(server.URL, "test-streaming-api-key"),
		request,
	)
	if stream != nil || !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("open = %+v, %v, want nil ErrInvalidRequest", stream, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid request sent %d upstream calls", calls.Load())
	}

	// 2. 空客户端、不安全 User-Agent 和互相冲突的时限均在构造阶段失败。
	invalidOptions := []StreamingClientOptions{
		{
			UserAgent:   "aster-gateway/stream-test",
			OpenTimeout: time.Second,
			IdleTimeout: time.Second,
			MaxDuration: time.Second,
		},
		{
			HTTPClient:  server.Client(),
			UserAgent:   "aster\nstream",
			OpenTimeout: time.Second,
			IdleTimeout: time.Second,
			MaxDuration: time.Second,
		},
		{
			HTTPClient:  server.Client(),
			UserAgent:   "aster-gateway/stream-test",
			OpenTimeout: 2 * time.Second,
			IdleTimeout: time.Second,
			MaxDuration: time.Second,
		},
	}
	for index, options := range invalidOptions {
		if _, optionErr := NewStreamingClientWithOptions(options); optionErr == nil {
			t.Errorf("NewStreamingClientWithOptions(case %d) error = nil", index)
		}
	}
}

// TestValidFinalStreamEvents 验证最终事件必须只有一个位于末尾的结束标记。
func TestValidFinalStreamEvents(t *testing.T) {
	// 1. 只有非空普通帧加末尾单一 Done 的结构合法。
	valid := []StreamEvent{
		{Bytes: []byte("data: {}\n\n")},
		{Bytes: []byte("data: [DONE]\n\n"), Done: true},
	}
	if !validFinalStreamEvents(valid) {
		t.Fatalf("valid final events were rejected")
	}

	// 2. 缺失、重复、提前或空字节的 Done 均必须拒绝。
	invalid := [][]StreamEvent{
		nil,
		{{Bytes: []byte("data: {}\n\n")}},
		{{Bytes: []byte("data: [DONE]\n\n"), Done: true}, {Bytes: []byte("data: {}\n\n")}},
		{{Bytes: []byte("data: [DONE]\n\n"), Done: true}, {Bytes: []byte("data: [DONE]\n\n"), Done: true}},
		{{Bytes: nil, Done: true}},
	}
	for index, events := range invalid {
		if validFinalStreamEvents(events) {
			t.Errorf("invalid final event case %d was accepted", index)
		}
	}
}

// TestReadGeminiSSEEvent 验证多行 data、控制事件和不完整帧的基础分帧。
func TestReadGeminiSSEEvent(t *testing.T) {
	// 1. 多个 data 行按 SSE 规则以换行拼接，event 与 id 字段不进入负载。
	reader := bufio.NewReader(strings.NewReader(
		"event: message\r\nid: 1\r\ndata: {\"a\":\r\ndata: 1}\r\n\r\n",
	))
	event, err := readGeminiSSEEvent(reader, 1024)
	if err != nil || event.skip || string(event.data) != "{\"a\":\n1}" {
		t.Fatalf("event = %+v, %v", event, err)
	}

	// 2. 注释事件静默跳过，缺少空行的事件被视为不完整。
	comment, err := readGeminiSSEEvent(
		bufio.NewReader(strings.NewReader(": ping\n\n")),
		1024,
	)
	if err != nil || !comment.skip {
		t.Fatalf("comment = %+v, %v", comment, err)
	}
	if _, err := readGeminiSSEEvent(
		bufio.NewReader(strings.NewReader("data: {}\n")),
		1024,
	); !errors.Is(err, errGeminiStreamFrameIncomplete) {
		t.Fatalf("incomplete frame error = %v", err)
	}
}

// streamClientTestNewClient 创建具有显式生命周期边界的 Gemini 流式测试客户端。
func streamClientTestNewClient(
	t *testing.T,
	httpClient *http.Client,
	openTimeout time.Duration,
	idleTimeout time.Duration,
	maxDuration time.Duration,
	now func() time.Time,
) *StreamingClient {
	// 1. 标记辅助函数，确保失败位置指向具体调用测试。
	t.Helper()
	client, err := NewStreamingClientWithOptions(StreamingClientOptions{
		HTTPClient:  httpClient,
		UserAgent:   "aster-gateway/stream-test",
		OpenTimeout: openTimeout,
		IdleTimeout: idleTimeout,
		MaxDuration: maxDuration,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("NewStreamingClientWithOptions() error = %v", err)
	}
	return client
}

// streamClientTestWriteData 使用 CRLF 写入并刷新一个完整 Gemini SSE data 事件。
func streamClientTestWriteData(writer http.ResponseWriter, data string) {
	// 1. data 字段后写入空行，确保客户端只读取完整帧。
	_, _ = io.WriteString(writer, "data: "+data+"\r\n\r\n")
	if flusher, ok := writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

// streamClientTestCollectEvents 读取正常结束的全部事件并验证后续稳定返回 EOF。
func streamClientTestCollectEvents(
	t *testing.T,
	stream *GenerateContentStream,
) []StreamEvent {
	// 1. 标记辅助函数并保证测试结束前释放上游正文。
	t.Helper()
	defer stream.Close()
	events := make([]StreamEvent, 0, 8)
	for {
		event, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		events = append(events, event)
	}

	// 2. 正常完成状态必须在重复读取时继续返回 EOF。
	if _, err := stream.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("Next(after EOF) error = %v, want io.EOF", err)
	}
	return events
}

// streamClientTestWaitSignal 在有界时间内等待服务端观察到请求取消。
func streamClientTestWaitSignal(
	t *testing.T,
	signal <-chan struct{},
	description string,
) {
	// 1. 标记辅助函数，并用宽裕测试时限防止服务端泄漏阻塞。
	t.Helper()
	select {
	case <-signal:
		return
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}
