package usage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Options 描述用量服务的随机源、时钟和租约配置。
type Options struct {
	// Random 是结算 ID 使用的密码学随机源。
	Random io.Reader
	// Now 提供当前时间；空值使用 time.Now。
	Now func() time.Time
	// ReservationTTL 是进程崩溃后预留自动失效的租约时长。
	ReservationTTL time.Duration
}

// Service 编排预留输入校验、随机 ID、幂等结算和查询。
type Service struct {
	// store 提供数据库事务和稳定查询能力。
	store Store
	// random 提供结算 ID 的随机字节。
	random io.Reader
	// now 提供可测试当前时间。
	now func() time.Time
	// reservationTTL 保存经过启动校验的租约时长。
	reservationTTL time.Duration
}

// NewService 校验依赖并创建用量结算服务。
func NewService(store Store, options Options) (*Service, error) {
	// 1. 仓储和租约必须在启动阶段完整配置。
	if store == nil || options.ReservationTTL < time.Minute || options.ReservationTTL > time.Hour {
		return nil, errors.New("usage service dependencies are invalid")
	}
	// 2. 空随机源和时钟使用生产安全默认值。
	if options.Random == nil {
		options.Random = rand.Reader
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &Service{
		store:          store,
		random:         options.Random,
		now:            options.Now,
		reservationTTL: options.ReservationTTL,
	}, nil
}

// Reserve 为一个已经认证且完成请求解析的模型调用建立额度租约。
func (s *Service) Reserve(ctx context.Context, input ReserveInput) (Reservation, error) {
	// 1. Principal、操作和可选最大输出值必须满足固定领域边界。
	if s == nil || s.store == nil || ctx == nil ||
		strings.TrimSpace(input.Principal.TokenID) == "" ||
		strings.TrimSpace(input.Principal.UserID) == "" ||
		!input.Operation.Valid() {
		return Reservation{}, ErrPrincipalUnavailable
	}
	maxOutputTokens := cloneTokenLimit(input.MaxOutputTokens)
	if maxOutputTokens != nil && (*maxOutputTokens < 1 || *maxOutputTokens > MaxTokenCount) {
		return Reservation{}, ErrInvalidOutputLimit
	}

	// 2. 每次请求生成独立 128 位随机结算 ID。
	var rawID [16]byte
	if _, err := io.ReadFull(s.random, rawID[:]); err != nil {
		return Reservation{}, fmt.Errorf("generate usage reservation ID: %w", err)
	}
	now := s.now().UTC()
	reservation := Reservation{
		ID:              hex.EncodeToString(rawID[:]),
		TokenID:         input.Principal.TokenID,
		UserID:          input.Principal.UserID,
		Operation:       input.Operation,
		MaxOutputTokens: maxOutputTokens,
		CreatedAt:       now,
		ExpiresAt:       now.Add(s.reservationTTL),
	}

	// 3. 仓储层在单个事务中检查身份当前状态、额度并写入预留。
	created, err := s.store.ReserveUsage(ctx, reservation, now)
	if err != nil {
		return Reservation{}, fmt.Errorf("reserve model usage: %w", err)
	}
	return created, nil
}

// Settle 把成功模型结果的预留转换为实际已用并返回公开记录。
func (s *Service) Settle(
	ctx context.Context,
	reservation Reservation,
	input SettlementInput,
) (Record, error) {
	// 1. 预留身份、最终路由元数据和用量必须完整且不包含请求正文。
	if s == nil || s.store == nil || ctx == nil ||
		strings.TrimSpace(reservation.ID) == "" ||
		strings.TrimSpace(reservation.TokenID) == "" ||
		strings.TrimSpace(reservation.UserID) == "" ||
		!reservation.Operation.Valid() ||
		!input.Provider.Valid() ||
		strings.TrimSpace(input.ChannelID) == "" ||
		strings.TrimSpace(input.Model) == "" ||
		len([]byte(input.Model)) > 512 ||
		!input.Metrics.Valid() {
		return Record{}, ErrInvalidMetrics
	}
	// 2. 有限预留的实际输出不得超过调用方声明的最大值。
	if reservation.MaxOutputTokens != nil &&
		input.Metrics.OutputTokens > *reservation.MaxOutputTokens {
		return Record{}, ErrUsageExceedsReservation
	}

	// 3. 仓储层负责状态单向转换、聚合守恒和重复结算内容比较。
	record, err := s.store.SettleUsage(ctx, Settlement{
		Reservation: reservation,
		Input:       input,
		SettledAt:   s.now().UTC(),
	})
	if err != nil {
		return Record{}, fmt.Errorf("settle model usage: %w", err)
	}
	return record, nil
}

// Release 幂等归还一个没有形成可结算结果的预留。
func (s *Service) Release(ctx context.Context, reservation Reservation) error {
	// 1. 空结算 ID 属于调用方生命周期错误，不能执行宽泛数据库更新。
	if s == nil || s.store == nil || ctx == nil || strings.TrimSpace(reservation.ID) == "" {
		return ErrReservationNotFound
	}
	// 2. 仓储层保证已结算记录不会被释放回退，重复释放仍然成功。
	if err := s.store.ReleaseUsage(ctx, reservation.ID, s.now().UTC()); err != nil {
		return fmt.Errorf("release model usage: %w", err)
	}
	return nil
}

// List 返回管理接口可见的已结算用量记录。
func (s *Service) List(ctx context.Context, options ListOptions) ([]Record, error) {
	// 1. 清理筛选条件并应用固定分页边界。
	if s == nil || s.store == nil || ctx == nil {
		return nil, errors.New("usage service is unavailable")
	}
	options.UserID = strings.TrimSpace(options.UserID)
	options.APITokenID = strings.TrimSpace(options.APITokenID)
	if options.Limit == 0 {
		options.Limit = 100
	}
	if options.Limit < 1 || options.Limit > 500 {
		return nil, &ValidationError{Message: "limit must be between 1 and 500"}
	}
	// 2. 仓储层只返回 settled 状态，不公开预留或释放的内部生命周期记录。
	records, err := s.store.ListSettledUsage(ctx, options)
	if err != nil {
		return nil, fmt.Errorf("list settled usage: %w", err)
	}
	return records, nil
}

// ValidationError 表示管理用量查询输入不符合固定边界。
type ValidationError struct {
	// Message 是可以安全返回的固定字段说明。
	Message string
}

// Error 实现 error 接口并返回安全校验说明。
func (e *ValidationError) Error() string {
	// 消息由服务层固定分支构造，不包含查询原值。
	return e.Message
}

// cloneTokenLimit 复制可选整数，避免调用方在预留后修改结算契约。
func cloneTokenLimit(value *int64) *int64 {
	// nil 保持无限或未声明语义；非空值返回独立副本。
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
