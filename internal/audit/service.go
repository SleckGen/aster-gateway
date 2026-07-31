package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// DefaultListLimit 是管理端未指定数量时返回的事件数。
const DefaultListLimit = 50

// MaxListLimit 是单次审计查询允许返回的最大事件数。
const MaxListLimit = 200

// Options 描述审计服务的随机源和时钟依赖。
type Options struct {
	// Random 提供审计事件 ID 的密码学随机字节。
	Random io.Reader
	// Now 提供当前时间；空值使用 time.Now。
	Now func() time.Time
}

// Service 编排事件校验、随机 ID、追加写入和管理查询。
type Service struct {
	// store 提供持久化只追加语义。
	store Store
	// random 提供不可预测事件 ID。
	random io.Reader
	// now 提供可测试当前时间。
	now func() time.Time
}

// NewService 校验仓储并创建审计服务。
func NewService(store Store, options Options) (*Service, error) {
	// 1. 审计没有可安全降级的空仓储，启动时必须显式提供。
	if store == nil {
		return nil, errors.New("audit store is unavailable")
	}
	// 2. 空随机源和时钟使用生产安全默认值。
	if options.Random == nil {
		options.Random = rand.Reader
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &Service{store: store, random: options.Random, now: options.Now}, nil
}

// Record 校验请求元数据、生成事件 ID 并同步追加审计事件。
func (s *Service) Record(ctx context.Context, input RecordInput) (Event, error) {
	// 1. 只接受固定动作、结果、合法状态码和有限长度的公开标识。
	if s == nil || s.store == nil || ctx == nil ||
		!input.Action.Valid() || !input.Outcome.Valid() ||
		input.HTTPStatus < 100 || input.HTTPStatus > 599 ||
		!validIdentifier(input.RequestID, true) ||
		!validIdentifier(input.ActorUserID, false) ||
		!validIdentifier(input.APITokenID, false) ||
		!validIdentifier(input.SubjectID, false) ||
		!validSubjectType(input.SubjectType) ||
		!validSourceIP(input.SourceIP) {
		return Event{}, ErrInvalidEvent
	}
	// 2. 生成独立 128 位随机事件 ID，不复用可被客户端观察的请求 ID。
	var rawID [16]byte
	if _, err := io.ReadFull(s.random, rawID[:]); err != nil {
		return Event{}, fmt.Errorf("generate audit event ID: %w", err)
	}
	event := Event{
		ID:          hex.EncodeToString(rawID[:]),
		RequestID:   input.RequestID,
		ActorUserID: input.ActorUserID,
		APITokenID:  input.APITokenID,
		Action:      input.Action,
		Outcome:     input.Outcome,
		SubjectType: input.SubjectType,
		SubjectID:   input.SubjectID,
		SourceIP:    input.SourceIP,
		HTTPStatus:  input.HTTPStatus,
		CreatedAt:   s.now().UTC(),
	}
	// 3. 仓储只接收已经封闭字段集合的完整事件。
	if err := s.store.AppendAuditEvent(ctx, event); err != nil {
		return Event{}, fmt.Errorf("append audit event: %w", err)
	}
	return event, nil
}

// List 校验筛选条件并返回稳定倒序的审计事件。
func (s *Service) List(ctx context.Context, options ListOptions) ([]Event, error) {
	// 1. 空枚举表示不筛选，非空值必须属于固定集合。
	if s == nil || s.store == nil || ctx == nil {
		return nil, errors.New("audit service is unavailable")
	}
	if options.Action != "" && !options.Action.Valid() {
		return nil, &ValidationError{Message: "action is invalid"}
	}
	if options.Outcome != "" && !options.Outcome.Valid() {
		return nil, &ValidationError{Message: "outcome is invalid"}
	}
	// 2. 标识只允许有限长度的不透明值，不尝试解释或拼接 SQL。
	options.ActorUserID = strings.TrimSpace(options.ActorUserID)
	options.APITokenID = strings.TrimSpace(options.APITokenID)
	if !validIdentifier(options.ActorUserID, false) {
		return nil, &ValidationError{Message: "actor_user_id is invalid"}
	}
	if !validIdentifier(options.APITokenID, false) {
		return nil, &ValidationError{Message: "api_token_id is invalid"}
	}
	// 3. 零值使用默认条数，显式值必须在公开上限内。
	if options.Limit == 0 {
		options.Limit = DefaultListLimit
	}
	if options.Limit < 1 || options.Limit > MaxListLimit {
		return nil, &ValidationError{Message: "limit must be between 1 and 200"}
	}
	events, err := s.store.ListAuditEvents(ctx, options)
	if err != nil {
		return nil, fmt.Errorf("list audit events: %w", err)
	}
	if events == nil {
		events = []Event{}
	}
	return events, nil
}

// validIdentifier 校验不可见控制字段不会进入审计库，并限制存储长度。
func validIdentifier(value string, required bool) bool {
	// 请求 ID 必填；其他标识允许空值表示身份尚未建立。
	if value == "" {
		return !required
	}
	if len(value) > 128 || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character == 0x7f {
			return false
		}
	}
	return true
}

// validSubjectType 只接受当前资源类型，空值表示动作没有具体资源主体。
func validSubjectType(value string) bool {
	switch value {
	case "", "user", "api_token", "provider_channel":
		return true
	default:
		return false
	}
}

// validSourceIP 接受规范 IP 或无法解析连接地址时的固定占位值。
func validSourceIP(value string) bool {
	return value == "unknown" || net.ParseIP(value) != nil
}
