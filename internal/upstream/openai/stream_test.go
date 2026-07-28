package openai

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestOpenEventStreamUsesProtocolSpec 验证通用内核使用协议路径、事件上限和校验器。
func TestOpenEventStreamUsesProtocolSpec(t *testing.T) {
	// 1. 构造一个检查受信相对路径和原始请求体的 TLS 上游。
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/custom-stream" {
			t.Errorf("request = %s %s", r.Method, r.URL.String())
		}
		requestBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		if string(requestBody) != `{"stream":true,"future":9007199254740993}` {
			t.Errorf("request body = %s", requestBody)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: item\n\n")
		_, _ = io.WriteString(w, "data: stop\n\n")
	}))
	t.Cleanup(upstream.Close)

	// 2. 注入只理解当前测试协议的事件校验器。
	validator := func(rawEvent []byte, dataLines [][]byte) (StreamEvent, error) {
		if len(dataLines) != 1 {
			return StreamEvent{}, errors.New("unexpected data line count")
		}
		payload := strings.TrimSpace(string(dataLines[0]))
		switch payload {
		case "item":
			return StreamEvent{Bytes: rawEvent}, nil
		case "stop":
			return StreamEvent{Bytes: rawEvent, Done: true}, nil
		default:
			return StreamEvent{}, errors.New("unexpected payload")
		}
	}
	client := newChatCompletionStreamTestClient(
		t,
		upstream.Client(),
		time.Second,
		time.Minute,
	)

	// 3. 打开并读取普通事件、终止事件以及终止后的 EOF。
	stream, err := client.openEventStream(
		context.Background(),
		resolvedChannel(upstream.URL+"/v1", "test-provider-stream-key"),
		eventStreamSpec{
			relativePath:  "custom-stream",
			requestBody:   []byte(`{"stream":true,"future":9007199254740993}`),
			maxEventBytes: 64,
			validateEvent: validator,
		},
	)
	if err != nil {
		t.Fatalf("openEventStream() error = %v", err)
	}
	defer stream.Close()
	item, itemErr := stream.Next()
	done, doneErr := stream.Next()
	_, eofErr := stream.Next()

	// 4. 内核完整保留原始事件，并严格在协议校验器标记后结束。
	if itemErr != nil ||
		doneErr != nil ||
		!bytes.Equal(item.Bytes, []byte("data: item\n\n")) ||
		!bytes.Equal(done.Bytes, []byte("data: stop\n\n")) ||
		!done.Done ||
		!errors.Is(eofErr, io.EOF) {
		t.Fatalf(
			"item = %#v/%v, done = %#v/%v, eof = %v",
			item,
			itemErr,
			done,
			doneErr,
			eofErr,
		)
	}
}

// TestReadEventStreamEventUsesProtocolLimit 验证事件大小上限由具体协议逐次提供。
func TestReadEventStreamEventUsesProtocolLimit(t *testing.T) {
	// 1. 使用远小于生产默认值的协议上限读取一个完整但超限的事件。
	reader := bufio.NewReaderSize(
		strings.NewReader("data: "+strings.Repeat("x", 32)+"\n\n"),
		8,
	)
	validator := func(rawEvent []byte, _ [][]byte) (StreamEvent, error) {
		return StreamEvent{Bytes: rawEvent}, nil
	}
	_, err := readEventStreamEvent(reader, 16, validator)

	// 2. 分帧器必须在调用协议校验器前返回统一超限哨兵。
	if !errors.Is(err, errEventStreamEventTooLarge) {
		t.Fatalf("readEventStreamEvent() error = %v", err)
	}
}
