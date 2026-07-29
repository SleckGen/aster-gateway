package anthropic

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aster-gateway/internal/modelapi"
	"aster-gateway/internal/provider"
)

// TestStreamingClientSendsRequestAndConvertsText 验证固定请求协议、文本事件、心跳、用量和终止标记。
func TestStreamingClientSendsRequestAndConvertsText(t *testing.T) {
	// 1. TLS 上游检查固定路径、请求头和仅发送一次的原生流式正文。
	credential := "test-streaming-api-key"
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.Method != http.MethodPost ||
			request.URL.Path != "/v1/messages" ||
			request.URL.RawQuery != "" {
			t.Errorf("request = %s %s", request.Method, request.URL.String())
		}
		if request.Header.Get("x-api-key") != credential ||
			request.Header.Get("anthropic-version") != APIVersion ||
			request.Header.Get("Content-Type") != "application/json" ||
			request.Header.Get("Accept") != "text/event-stream" ||
			request.Header.Get("Accept-Encoding") != "identity" ||
			request.Header.Get("User-Agent") != "aster-gateway/stream-test" {
			t.Errorf("unexpected headers: %+v", request.Header)
		}
		if request.Header.Get("Authorization") != "" ||
			request.Header.Get("anthropic-beta") != "" {
			t.Errorf("downstream-only headers leaked: %+v", request.Header)
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		wantBody := `{"model":"claude-stream","max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}],"stream":true}`
		if string(body) != wantBody {
			t.Errorf("request body = %s, want %s", body, wantBody)
		}
		if strings.Contains(string(body), "include_usage") {
			t.Errorf("request body leaked downstream include_usage: %s", body)
		}

		// 2. 使用 CRLF 分帧发送完整 Anthropic 文本流，中间心跳不得生成下游事件。
		writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		streamTestWriteEvent(
			writer,
			"message_start",
			`{"type":"message_start","message":{"id":"msg_http_stream","type":"message","role":"assistant","content":[],"model":"claude-stream","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":0}}}`,
		)
		streamTestWriteEvent(writer, "ping", `{"type":"ping"}`)
		streamTestWriteEvent(
			writer,
			"content_block_start",
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"你"}}`,
		)
		streamTestWriteEvent(
			writer,
			"content_block_delta",
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"好"}}`,
		)
		streamTestWriteEvent(
			writer,
			"content_block_stop",
			`{"type":"content_block_stop","index":0}`,
		)
		streamTestWriteEvent(
			writer,
			"message_delta",
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
		)
		streamTestWriteEvent(writer, "message_stop", `{"type":"message_stop"}`)
	}))
	t.Cleanup(server.Close)
	client := streamTestNewClient(
		t,
		server.Client(),
		500*time.Millisecond,
		500*time.Millisecond,
		2*time.Second,
		func() time.Time {
			// 1. 固定时间确保全部输出块具有可精确断言的创建时间。
			return time.Unix(9, 0)
		},
	)

	// 3. 打开流并持续读取，直到正常 message_stop 转换为 EOF。
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		streamTestResolvedChannel(server.URL+"/v1", credential),
		streamTestChatRequest(true),
	)
	if err != nil {
		t.Fatalf("CreateChatCompletionStream() error = %v", err)
	}
	events := streamTestCollectEvents(t, stream)

	// 4. 单个 message_stop 展开为用量块和 DONE，心跳与停止内容块不产生输出。
	wantFrames := []string{
		`data: {"id":"msg_http_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n",
		`data: {"id":"msg_http_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[{"index":0,"delta":{"content":"你"},"finish_reason":null}]}` + "\n\n",
		`data: {"id":"msg_http_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[{"index":0,"delta":{"content":"好"},"finish_reason":null}]}` + "\n\n",
		`data: {"id":"msg_http_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		`data: {"id":"msg_http_stream","object":"chat.completion.chunk","created":9,"model":"claude-stream","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}` + "\n\n",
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

// TestStreamingClientRejectsProtocolViolations 验证媒体类型、重复 JSON 字段、超限事件和提前 EOF。
func TestStreamingClientRejectsProtocolViolations(t *testing.T) {
	// 1. cases 为每个协议错误提供独立响应，并声明读取前允许成功交付的事件数。
	cases := []struct {
		// name 是子测试名称。
		name string
		// contentType 是上游响应媒体类型。
		contentType string
		// writeBody 生成一个非法或不完整的 SSE 正文。
		writeBody func(http.ResponseWriter)
		// successfulEvents 是错误前可以正常读取的输出数。
		successfulEvents int
		// kind 是期望的稳定错误分类。
		kind error
	}{
		{
			name:        "wrong media type",
			contentType: "application/json",
			writeBody: func(writer http.ResponseWriter) {
				// 1. 正文内容不影响响应头阶段的拒绝。
				_, _ = io.WriteString(writer, `{}`)
			},
			kind: ErrInvalidResponse,
		},
		{
			name:        "duplicate JSON field",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				// 1. 重复 type 字段必须在进入转换器前被严格校验拒绝。
				streamTestWriteEvent(writer, "ping", `{"type":"ping","type":"ping"}`)
			},
			kind: ErrInvalidResponse,
		},
		{
			name:        "oversized event",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				// 1. 单行 data 超过完整事件硬上限，读取器必须提前终止。
				_, _ = io.WriteString(
					writer,
					"event: ping\ndata: "+strings.Repeat("x", maxAnthropicStreamEventBytes)+"\n\n",
				)
			},
			kind: ErrInvalidResponse,
		},
		{
			name:        "early EOF",
			contentType: "text/event-stream",
			writeBody: func(writer http.ResponseWriter) {
				// 1. 已开始但缺少 message_stop 的流在底层 EOF 时属于上游不可用。
				streamTestWriteEvent(
					writer,
					"message_start",
					`{"type":"message_start","message":{"id":"msg_early","type":"message","role":"assistant","content":[],"model":"claude-stream","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0}}}`,
				)
			},
			successfulEvents: 1,
			kind:             ErrUnavailable,
		},
	}

	// 2. 每个响应都只能调用一次，错误前输出数量和最终分类必须稳定。
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writer.Header().Set("Content-Type", test.contentType)
				test.writeBody(writer)
			}))
			t.Cleanup(server.Close)
			client := streamTestNewClient(
				t,
				server.Client(),
				500*time.Millisecond,
				500*time.Millisecond,
				2*time.Second,
				time.Now,
			)

			// 3. 非 SSE 媒体类型在打开阶段失败，其余错误在读取事件时暴露。
			stream, err := client.CreateChatCompletionStream(
				context.Background(),
				streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
				streamTestChatRequest(false),
			)
			if test.contentType != "text/event-stream" {
				if !errors.Is(err, test.kind) || stream != nil {
					t.Fatalf("open = %+v, %v, want nil %v", stream, err, test.kind)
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
				if _, nextErr := stream.Next(); !errors.Is(nextErr, test.kind) {
					t.Fatalf("Next(error) = %v, want %v", nextErr, test.kind)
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
		server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			<-releaseHandler
		}))
		t.Cleanup(server.Close)
		defer close(releaseHandler)
		client := streamTestNewClient(
			t,
			server.Client(),
			40*time.Millisecond,
			200*time.Millisecond,
			time.Second,
			time.Now,
		)

		// 2. 响应头未在打开时限内返回，公开调用直接得到超时分类。
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
			streamTestChatRequest(false),
		)
		if !errors.Is(err, ErrTimeout) || stream != nil {
			t.Fatalf("open = %+v, %v, want nil ErrTimeout", stream, err)
		}
	})

	// 3. 已收到 SSE 响应头但没有任何事件时，Next 必须在空闲时限内结束。
	t.Run("idle timeout", func(t *testing.T) {
		requestCanceled := make(chan struct{})
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			writer.(http.Flusher).Flush()
			<-request.Context().Done()
			close(requestCanceled)
		}))
		t.Cleanup(server.Close)
		client := streamTestNewClient(
			t,
			server.Client(),
			500*time.Millisecond,
			40*time.Millisecond,
			time.Second,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
			streamTestChatRequest(false),
		)
		if err != nil {
			t.Fatalf("CreateChatCompletionStream() error = %v", err)
		}
		defer stream.Close()

		// 4. 空闲计时器取消阻塞读取并传播稳定超时分类。
		if _, err := stream.Next(); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Next() error = %v, want ErrTimeout", err)
		}
		streamTestWaitSignal(t, requestCanceled, "idle request cancellation")
	})

	// 5. 持续 ping 会刷新空闲时限，但不能绕过完整流最大时长。
	t.Run("maximum duration", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			writer.(http.Flusher).Flush()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					streamTestWriteEvent(writer, "ping", `{"type":"ping"}`)
				case <-request.Context().Done():
					return
				}
			}
		}))
		t.Cleanup(server.Close)
		client := streamTestNewClient(
			t,
			server.Client(),
			200*time.Millisecond,
			100*time.Millisecond,
			300*time.Millisecond,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
			streamTestChatRequest(false),
		)
		if err != nil {
			t.Fatalf("CreateChatCompletionStream() error = %v", err)
		}
		defer stream.Close()

		// 6. 心跳保持静默，最终由最大时长计时器结束 Next。
		if _, err := stream.Next(); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Next() error = %v, want ErrTimeout", err)
		}
	})
}

// TestStreamingClientPropagatesCancellation 验证调用方取消会中断正文读取和上游请求。
func TestStreamingClientPropagatesCancellation(t *testing.T) {
	// 1. 上游先交付响应头，再等待请求上下文被客户端取消。
	requestCanceled := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
		close(requestCanceled)
	}))
	t.Cleanup(server.Close)
	client := streamTestNewClient(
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
		streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
		streamTestChatRequest(false),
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
	streamTestWaitSignal(t, requestCanceled, "caller request cancellation")
}

// TestStreamingClientHandlesErrorResponses 验证错误状态、诊断脱敏、大小边界和正文读取超时。
func TestStreamingClientHandlesErrorResponses(t *testing.T) {
	// 1. 速率限制正文中的敏感消息和非法诊断标识不能进入返回错误。
	t.Run("safe diagnostics", func(t *testing.T) {
		secretMessage := "sensitive streaming upstream message"
		var calls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			writer.Header().Set("request-id", "req/unsafe")
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(
				writer,
				`{"type":"error","error":{"type":"rate/limit","message":"`+secretMessage+`"}}`,
			)
		}))
		t.Cleanup(server.Close)
		client := streamTestNewClient(
			t,
			server.Client(),
			500*time.Millisecond,
			500*time.Millisecond,
			2*time.Second,
			time.Now,
		)

		// 2. 状态分类保留，所有未经白名单允许的可变诊断字段被清空。
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
			streamTestChatRequest(false),
		)
		if !errors.Is(err, ErrRateLimited) || stream != nil {
			t.Fatalf("open = %+v, %v, want nil ErrRateLimited", stream, err)
		}
		if strings.Contains(err.Error(), secretMessage) ||
			strings.Contains(err.Error(), "test-streaming-api-key") {
			t.Fatalf("error leaked sensitive value: %v", err)
		}
		var upstreamErr *Error
		if !errors.As(err, &upstreamErr) ||
			upstreamErr.RequestID != "" ||
			upstreamErr.Type != "" {
			t.Fatalf("unsafe diagnostics = %+v", upstreamErr)
		}
		if calls.Load() != 1 {
			t.Fatalf("upstream calls = %d, want 1", calls.Load())
		}
	})

	// 3. 超限错误正文仍按 HTTP 状态分类，并且不会触发重试。
	t.Run("oversized body", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			writer.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(writer, strings.Repeat("x", int(maxErrorResponseBytes)+1))
		}))
		t.Cleanup(server.Close)
		client := streamTestNewClient(
			t,
			server.Client(),
			500*time.Millisecond,
			500*time.Millisecond,
			2*time.Second,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
			streamTestChatRequest(false),
		)
		if !errors.Is(err, ErrAuthentication) || stream != nil {
			t.Fatalf("open = %+v, %v, want nil ErrAuthentication", stream, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("upstream calls = %d, want 1", calls.Load())
		}
	})

	// 4. 已收到错误状态但正文长期不结束时，读取必须受空闲时限约束。
	t.Run("stalled body", func(t *testing.T) {
		requestCanceled := make(chan struct{})
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.WriteHeader(http.StatusTooManyRequests)
			writer.(http.Flusher).Flush()
			<-request.Context().Done()
			close(requestCanceled)
		}))
		t.Cleanup(server.Close)
		client := streamTestNewClient(
			t,
			server.Client(),
			500*time.Millisecond,
			40*time.Millisecond,
			time.Second,
			time.Now,
		)
		stream, err := client.CreateChatCompletionStream(
			context.Background(),
			streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
			streamTestChatRequest(false),
		)
		if !errors.Is(err, ErrTimeout) || stream != nil {
			t.Fatalf("open = %+v, %v, want nil ErrTimeout", stream, err)
		}
		streamTestWaitSignal(t, requestCanceled, "error body cancellation")
	})
}

// TestStreamingClientRejectsRedirects 验证客户端不会把凭据转发到重定向目标。
func TestStreamingClientRejectsRedirects(t *testing.T) {
	// 1. 目标服务只记录调用次数，任何命中都表示认证信息存在泄露风险。
	var targetCalls atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		targetCalls.Add(1)
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	// 2. 来源服务返回保留方法的临时重定向。
	var sourceCalls atomic.Int32
	source := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sourceCalls.Add(1)
		http.Redirect(writer, request, target.URL+"/v1/messages", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(source.Close)
	client := streamTestNewClient(
		t,
		source.Client(),
		500*time.Millisecond,
		500*time.Millisecond,
		2*time.Second,
		time.Now,
	)

	// 3. 重定向状态作为无效响应返回，目标服务必须保持零调用。
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		streamTestResolvedChannel(source.URL+"/v1", "test-streaming-api-key"),
		streamTestChatRequest(false),
	)
	if !errors.Is(err, ErrInvalidResponse) || stream != nil {
		t.Fatalf("open = %+v, %v, want nil ErrInvalidResponse", stream, err)
	}
	if sourceCalls.Load() != 1 || targetCalls.Load() != 0 {
		t.Fatalf("redirect calls = source %d, target %d", sourceCalls.Load(), targetCalls.Load())
	}
}

// TestStreamingClientRejectsInvalidLocalInput 验证构造参数和非流式请求不会触发网络发送。
func TestStreamingClientRejectsInvalidLocalInput(t *testing.T) {
	// 1. 非流式请求应在转换或发送前被公开入口拒绝。
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	t.Cleanup(server.Close)
	client, err := NewStreamingClient(server.Client(), "aster-gateway/stream-test")
	if err != nil {
		t.Fatalf("NewStreamingClient() error = %v", err)
	}
	request := streamTestChatRequest(false)
	request.Stream = false
	stream, err := client.CreateChatCompletionStream(
		context.Background(),
		streamTestResolvedChannel(server.URL, "test-streaming-api-key"),
		request,
	)
	if !errors.Is(err, ErrInvalidRequest) || stream != nil {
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

// streamTestNewClient 创建具有显式生命周期边界的 Anthropic 流式测试客户端。
func streamTestNewClient(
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

// streamTestChatRequest 返回流式客户端测试使用的最小合法规范化请求。
func streamTestChatRequest(includeUsage bool) modelapi.ChatRequest {
	// 1. 每次返回独立切片，并显式启用流式响应和可选最终用量块。
	return modelapi.ChatRequest{
		Model:        "claude-stream",
		MaxTokens:    32,
		Stream:       true,
		IncludeUsage: includeUsage,
		Messages: []modelapi.Message{{
			Role: modelapi.RoleUser,
			Content: []modelapi.ContentPart{{
				Kind: modelapi.ContentPartText,
				Text: "hello",
			}},
		}},
		ToolChoice: modelapi.ToolChoice{Kind: modelapi.ToolChoiceNone},
	}
}

// streamTestResolvedChannel 构造启用的 Anthropic 流式测试渠道。
func streamTestResolvedChannel(baseURL string, credential string) provider.ResolvedChannel {
	// 1. 测试直接构造已经完成领域校验的内部渠道。
	return provider.ResolvedChannel{
		Channel: provider.Channel{
			ID:       "ffeeddccbbaa99887766554433221100",
			Provider: provider.KindAnthropic,
			BaseURL:  baseURL,
			Status:   provider.StatusActive,
		},
		Credential: credential,
	}
}

// streamTestWriteEvent 使用 CRLF 写入并刷新一个完整 SSE 事件。
func streamTestWriteEvent(writer http.ResponseWriter, name string, data string) {
	// 1. event 与 data 字段后写入空行，确保客户端只读取完整帧。
	_, _ = io.WriteString(writer, "event: "+name+"\r\ndata: "+data+"\r\n\r\n")
	if flusher, ok := writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

// streamTestCollectEvents 读取正常结束的全部事件并验证后续稳定返回 EOF。
func streamTestCollectEvents(t *testing.T, stream *MessageStream) []StreamEvent {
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

// streamTestWaitSignal 在有界时间内等待服务端观察到请求取消。
func streamTestWaitSignal(t *testing.T, signal <-chan struct{}, description string) {
	// 1. 标记辅助函数，并用宽裕测试时限防止服务端泄漏阻塞。
	t.Helper()
	select {
	case <-signal:
		return
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}
