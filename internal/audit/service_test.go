package audit

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

// serviceStoreStub 保存审计服务写入和查询测试状态。
type serviceStoreStub struct {
	// appended 是最近追加的完整事件。
	appended Event
	// listed 是查询应返回的事件集合。
	listed []Event
	// options 是最近一次查询收到的规范化条件。
	options ListOptions
	// err 是写入或查询应返回的预设错误。
	err error
}

// AppendAuditEvent 保存事件或返回预设错误。
func (s *serviceStoreStub) AppendAuditEvent(_ context.Context, event Event) error {
	s.appended = event
	return s.err
}

// ListAuditEvents 保存条件并返回预设结果。
func (s *serviceStoreStub) ListAuditEvents(_ context.Context, options ListOptions) ([]Event, error) {
	s.options = options
	return s.listed, s.err
}

// TestServiceRecordsClosedAuditEvent 验证随机 ID、UTC 时间和全部安全元数据写入。
func TestServiceRecordsClosedAuditEvent(t *testing.T) {
	// Arrange：固定随机源和带时区时钟，便于精确验证输出。
	store := &serviceStoreStub{}
	now := time.Date(2026, 7, 31, 23, 0, 0, 0, time.FixedZone("test", 8*60*60))
	service, err := NewService(store, Options{
		Random: bytes.NewReader(bytes.Repeat([]byte{0xab}, 16)),
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Act：记录一个管理员创建令牌的成功事件。
	event, err := service.Record(context.Background(), RecordInput{
		RequestID:   "00112233445566778899aabbccddeeff",
		ActorUserID: "user-1",
		Action:      ActionAPITokenCreate,
		Outcome:     OutcomeSuccess,
		SubjectType: "api_token",
		SubjectID:   "token-1",
		SourceIP:    "192.0.2.10",
		HTTPStatus:  201,
	})
	if err != nil {
		t.Fatalf("Record() error = %v", err)
	}

	// Assert：事件 ID 独立于请求 ID，时间规范化为 UTC。
	if event.ID != "abababababababababababababababab" ||
		event.ID == event.RequestID ||
		!event.CreatedAt.Equal(now.UTC()) ||
		store.appended.SubjectID != "token-1" {
		t.Fatalf("event = %+v, stored = %+v", event, store.appended)
	}
}

// TestServiceRejectsUnsafeEventMetadata 验证未知枚举、来源和控制字符不会进入仓储。
func TestServiceRejectsUnsafeEventMetadata(t *testing.T) {
	// Arrange：创建具有足够随机字节的服务。
	store := &serviceStoreStub{}
	service, err := NewService(store, Options{Random: bytes.NewReader(make([]byte, 64))})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	valid := RecordInput{
		RequestID: "00112233445566778899aabbccddeeff",
		Action:    ActionLogin, Outcome: OutcomeDenied,
		SourceIP: "unknown", HTTPStatus: 401,
	}

	// 每个变体分别破坏一个封闭字段。
	variants := []RecordInput{valid, valid, valid, valid}
	variants[0].Action = "request." + ActionLogin
	variants[1].Outcome = "maybe"
	variants[2].SourceIP = "client supplied"
	variants[3].SubjectID = "token\nsecret"
	for _, input := range variants {
		if _, err := service.Record(context.Background(), input); !errors.Is(err, ErrInvalidEvent) {
			t.Fatalf("Record(%+v) error = %v", input, err)
		}
	}
}

// TestServiceListAppliesDefaultsAndValidation 验证查询默认数量与固定筛选校验。
func TestServiceListAppliesDefaultsAndValidation(t *testing.T) {
	// Arrange：空仓储结果应被规范化为空数组。
	store := &serviceStoreStub{}
	service, err := NewService(store, Options{})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	events, err := service.List(context.Background(), ListOptions{Action: ActionLogin})
	if err != nil || events == nil || store.options.Limit != DefaultListLimit {
		t.Fatalf("List() = %+v, %v, options = %+v", events, err, store.options)
	}
	if _, err := service.List(context.Background(), ListOptions{Limit: MaxListLimit + 1}); err == nil {
		t.Fatal("List() accepted oversized limit")
	}
}
