package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/provider"
	"aster-gateway/internal/usage"
)

// storedUsage 保存用量状态机的完整持久化快照。
type storedUsage struct {
	// reservation 是创建时不可变的预留字段。
	reservation usage.Reservation
	// status 是记录当前所处的单向状态。
	status usage.Status
	// provider 是成功结算后写入的可选服务商。
	provider sql.NullString
	// channelID 是成功结算后写入的可选渠道 ID。
	channelID sql.NullString
	// model 是成功结算后写入的可选上游模型名。
	model sql.NullString
	// inputTokens 是成功结算后的可选输入令牌数。
	inputTokens sql.NullInt64
	// outputTokens 是成功结算后的可选输出令牌数。
	outputTokens sql.NullInt64
	// totalTokens 是成功结算后的可选总令牌数。
	totalTokens sql.NullInt64
	// settledAt 是首次结算时间。
	settledAt sql.NullTime
}

// ReserveUsage 原子清理过期租约、占用可用额度并创建预留记录。
func (s *Store) ReserveUsage(
	ctx context.Context,
	reservation usage.Reservation,
	now time.Time,
) (usage.Reservation, error) {
	// 1. 有限和无限令牌都记录声明上限，但只有声明值会进入聚合预留量。
	reservedOutput := int64(0)
	if reservation.MaxOutputTokens != nil {
		reservedOutput = *reservation.MaxOutputTokens
	}
	reservation.ReservedOutputTokens = reservedOutput

	// 2. 同一事务先回收当前令牌的过期租约，再通过条件更新竞争额度。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return usage.Reservation{}, fmt.Errorf("begin usage reservation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := cleanupExpiredUsageReservationsTx(ctx, tx, reservation.TokenID, now); err != nil {
		return usage.Reservation{}, err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE api_tokens
		SET output_tokens_reserved = output_tokens_reserved + ?
		WHERE id = ?
			AND user_id = ?
			AND status = ?
			AND (expires_at IS NULL OR expires_at > ?)
			AND EXISTS (
				SELECT 1 FROM users
				WHERE users.id = api_tokens.user_id AND users.status = ?
			)
			AND (? IS NOT NULL OR output_token_limit IS NULL)
			AND (
				output_token_limit IS NULL OR
				? <= output_token_limit - output_tokens_used - output_tokens_reserved
			)
	`,
		reservedOutput,
		reservation.TokenID,
		reservation.UserID,
		apitoken.StatusActive,
		now,
		identity.StatusActive,
		reservation.MaxOutputTokens,
		reservedOutput,
	)
	if err != nil {
		return usage.Reservation{}, fmt.Errorf("reserve API token output quota: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return usage.Reservation{}, fmt.Errorf("read usage reservation count: %w", err)
	}
	if affected == 0 {
		return usage.Reservation{}, classifyReservationFailure(ctx, tx, reservation, now)
	}

	// 3. 额度占用成功后写入同一事务内的幂等记录。
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO usage_records (
			id, api_token_id, user_id, operation, max_output_tokens,
			reserved_output_tokens, status, created_at, expires_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		reservation.ID,
		reservation.TokenID,
		reservation.UserID,
		reservation.Operation,
		reservation.MaxOutputTokens,
		reservation.ReservedOutputTokens,
		usage.StatusReserved,
		reservation.CreatedAt,
		reservation.ExpiresAt,
	); err != nil {
		return usage.Reservation{}, fmt.Errorf("insert usage reservation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return usage.Reservation{}, fmt.Errorf("commit usage reservation: %w", err)
	}
	return reservation, nil
}

// classifyReservationFailure 把条件更新失败转换为稳定的用量领域错误。
func classifyReservationFailure(
	ctx context.Context,
	tx *sql.Tx,
	reservation usage.Reservation,
	now time.Time,
) error {
	// 1. 重新读取身份和额度状态，仅用于错误分类，不改变并发安全结论。
	var userID string
	var tokenStatus apitoken.Status
	var expiresAt sql.NullTime
	var ownerStatus identity.Status
	var limit sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT t.user_id, t.status, t.expires_at, u.status, t.output_token_limit
		FROM api_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE t.id = ?
	`, reservation.TokenID).Scan(&userID, &tokenStatus, &expiresAt, &ownerStatus, &limit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return usage.ErrPrincipalUnavailable
		}
		return fmt.Errorf("classify usage reservation: %w", err)
	}
	// 2. 身份、状态或有效期变化优先归类为调用主体不可用。
	if userID != reservation.UserID ||
		tokenStatus != apitoken.StatusActive ||
		ownerStatus != identity.StatusActive ||
		(expiresAt.Valid && !expiresAt.Time.After(now)) {
		return usage.ErrPrincipalUnavailable
	}
	// 3. 有限令牌缺少请求上限和可用余额不足使用不同客户端错误。
	if limit.Valid && reservation.MaxOutputTokens == nil {
		return usage.ErrOutputLimitRequired
	}
	return usage.ErrQuotaExceeded
}

// SettleUsage 把预留原子转换为实际用量，并对重复结算执行内容幂等校验。
func (s *Store) SettleUsage(ctx context.Context, settlement usage.Settlement) (usage.Record, error) {
	// 1. 首条语句取得令牌写锁，避免多个结算事务从相同聚合快照同时升级。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return usage.Record{}, fmt.Errorf("begin usage settlement: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		UPDATE api_tokens
		SET output_tokens_used = output_tokens_used
		WHERE id = (SELECT api_token_id FROM usage_records WHERE id = ?)
	`, settlement.Reservation.ID); err != nil {
		return usage.Record{}, fmt.Errorf("lock API token for usage settlement: %w", err)
	}
	stored, err := readStoredUsage(ctx, tx, settlement.Reservation.ID)
	if err != nil {
		return usage.Record{}, err
	}
	if !sameReservation(stored.reservation, settlement.Reservation) {
		return usage.Record{}, usage.ErrSettlementConflict
	}

	// 2. 已结算记录仅在最终内容完全相同时返回原记录；已释放记录不可复活。
	if stored.status == usage.StatusSettled {
		record, err := stored.record()
		if err != nil {
			return usage.Record{}, err
		}
		if !sameSettlementInput(record, settlement.Input) {
			return usage.Record{}, usage.ErrSettlementConflict
		}
		return record, nil
	}
	if stored.status == usage.StatusReleased {
		return usage.Record{}, usage.ErrReservationClosed
	}
	if !stored.reservation.ExpiresAt.After(settlement.SettledAt) {
		if err := releaseStoredUsageTx(ctx, tx, stored.reservation, settlement.SettledAt); err != nil {
			return usage.Record{}, err
		}
		if err := tx.Commit(); err != nil {
			return usage.Record{}, fmt.Errorf("commit expired usage release: %w", err)
		}
		return usage.Record{}, usage.ErrReservationClosed
	}

	// 3. 实际输出不能突破数据库中冻结的请求上限。
	if stored.reservation.MaxOutputTokens != nil &&
		settlement.Input.Metrics.OutputTokens > *stored.reservation.MaxOutputTokens {
		return usage.Record{}, usage.ErrUsageExceedsReservation
	}

	// 4. 聚合计数器释放全部预留并只累加最终有效尝试的实际输出。
	result, err := tx.ExecContext(ctx, `
		UPDATE api_tokens
		SET output_tokens_reserved = output_tokens_reserved - ?,
			output_tokens_used = output_tokens_used + ?
		WHERE id = ?
			AND output_tokens_reserved >= ?
			AND output_tokens_used <= ? - ?
	`,
		stored.reservation.ReservedOutputTokens,
		settlement.Input.Metrics.OutputTokens,
		stored.reservation.TokenID,
		stored.reservation.ReservedOutputTokens,
		apitoken.MaxOutputTokenLimit,
		settlement.Input.Metrics.OutputTokens,
	)
	if err != nil {
		return usage.Record{}, fmt.Errorf("apply settled usage counters: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return usage.Record{}, fmt.Errorf("read settled usage counter update: %w", err)
	}
	if affected != 1 {
		return usage.Record{}, usage.ErrSettlementConflict
	}

	// 5. 状态只允许从 reserved 单向迁移到 settled，并保存路由审计字段。
	result, err = tx.ExecContext(ctx, `
		UPDATE usage_records
		SET status = ?, provider = ?, channel_id = ?, model = ?,
			input_tokens = ?, output_tokens = ?, total_tokens = ?, settled_at = ?
		WHERE id = ? AND status = ?
	`,
		usage.StatusSettled,
		settlement.Input.Provider,
		settlement.Input.ChannelID,
		settlement.Input.Model,
		settlement.Input.Metrics.InputTokens,
		settlement.Input.Metrics.OutputTokens,
		settlement.Input.Metrics.TotalTokens,
		settlement.SettledAt,
		stored.reservation.ID,
		usage.StatusReserved,
	)
	if err != nil {
		return usage.Record{}, fmt.Errorf("settle usage record: %w", err)
	}
	if affected, err = result.RowsAffected(); err != nil || affected != 1 {
		if err != nil {
			return usage.Record{}, fmt.Errorf("read settled usage record count: %w", err)
		}
		return usage.Record{}, usage.ErrSettlementConflict
	}
	if err := tx.Commit(); err != nil {
		return usage.Record{}, fmt.Errorf("commit usage settlement: %w", err)
	}
	return usage.Record{
		ID:         stored.reservation.ID,
		APITokenID: stored.reservation.TokenID,
		UserID:     stored.reservation.UserID,
		Operation:  stored.reservation.Operation,
		Provider:   settlement.Input.Provider,
		ChannelID:  settlement.Input.ChannelID,
		Model:      settlement.Input.Model,
		Metrics:    settlement.Input.Metrics,
		SettledAt:  settlement.SettledAt.UTC(),
	}, nil
}

// ReleaseUsage 幂等归还尚未成功结算的预留量。
func (s *Store) ReleaseUsage(ctx context.Context, id string, releasedAt time.Time) error {
	// 1. 首条语句取得令牌写锁，再读取当前状态；不存在 ID 保持明确错误。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage release: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		UPDATE api_tokens
		SET output_tokens_reserved = output_tokens_reserved
		WHERE id = (SELECT api_token_id FROM usage_records WHERE id = ?)
	`, id); err != nil {
		return fmt.Errorf("lock API token for usage release: %w", err)
	}
	stored, err := readStoredUsage(ctx, tx, id)
	if err != nil {
		return err
	}
	if stored.status != usage.StatusReserved {
		return nil
	}
	// 2. 同一事务减少聚合预留并迁移记录状态。
	if err := releaseStoredUsageTx(ctx, tx, stored.reservation, releasedAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage release: %w", err)
	}
	return nil
}

// releaseStoredUsageTx 在现有事务中归还一条可信预留记录。
func releaseStoredUsageTx(
	ctx context.Context,
	tx *sql.Tx,
	reservation usage.Reservation,
	releasedAt time.Time,
) error {
	// 1. 聚合计数器必须至少包含该记录最初占用的数量。
	result, err := tx.ExecContext(ctx, `
		UPDATE api_tokens
		SET output_tokens_reserved = output_tokens_reserved - ?
		WHERE id = ? AND output_tokens_reserved >= ?
	`, reservation.ReservedOutputTokens, reservation.TokenID, reservation.ReservedOutputTokens)
	if err != nil {
		return fmt.Errorf("release API token output quota: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read released output quota count: %w", err)
	}
	if affected != 1 {
		return usage.ErrSettlementConflict
	}
	// 2. 条件状态更新防止重复释放同一预留。
	result, err = tx.ExecContext(ctx, `
		UPDATE usage_records
		SET status = ?, released_at = ?
		WHERE id = ? AND status = ?
	`, usage.StatusReleased, releasedAt, reservation.ID, usage.StatusReserved)
	if err != nil {
		return fmt.Errorf("release usage record: %w", err)
	}
	if affected, err = result.RowsAffected(); err != nil || affected != 1 {
		if err != nil {
			return fmt.Errorf("read released usage record count: %w", err)
		}
		return usage.ErrSettlementConflict
	}
	return nil
}

// cleanupExpiredUsageReservationsTx 批量释放指定令牌已经到期的活动预留。
func cleanupExpiredUsageReservationsTx(
	ctx context.Context,
	tx *sql.Tx,
	tokenID string,
	now time.Time,
) error {
	// 1. 以写语句开场并通过子查询精确扣减过期预留总量，同时取得令牌写锁。
	result, err := tx.ExecContext(ctx, `
		UPDATE api_tokens
		SET output_tokens_reserved = output_tokens_reserved - COALESCE((
			SELECT SUM(reserved_output_tokens)
			FROM usage_records
			WHERE api_token_id = ? AND status = ? AND expires_at <= ?
		), 0)
		WHERE id = ?
			AND output_tokens_reserved >= COALESCE((
				SELECT SUM(reserved_output_tokens)
				FROM usage_records
				WHERE api_token_id = ? AND status = ? AND expires_at <= ?
			), 0)
	`,
		tokenID, usage.StatusReserved, now,
		tokenID,
		tokenID, usage.StatusReserved, now,
	)
	if err != nil {
		return fmt.Errorf("release expired output quota: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read expired output quota count: %w", err)
	}
	if affected == 0 {
		// 令牌不存在时由调用方后续身份读取分类；存在则说明聚合计数器已经失守。
		var tokenExists int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM api_tokens WHERE id = ?
		`, tokenID).Scan(&tokenExists); err != nil {
			return fmt.Errorf("check expired reservation token: %w", err)
		}
		if tokenExists > 0 {
			return usage.ErrSettlementConflict
		}
		return nil
	}
	// 2. 明细状态与上方聚合计数器在同一事务中同步变化。
	if _, err := tx.ExecContext(ctx, `
		UPDATE usage_records
		SET status = ?, released_at = ?
		WHERE api_token_id = ? AND status = ? AND expires_at <= ?
	`, usage.StatusReleased, now, tokenID, usage.StatusReserved, now); err != nil {
		return fmt.Errorf("close expired usage reservations: %w", err)
	}
	return nil
}

// readStoredUsage 按 ID 读取完整用量状态机记录。
func readStoredUsage(ctx context.Context, tx *sql.Tx, id string) (storedUsage, error) {
	// 查询字段顺序与下方扫描顺序固定对应。
	row := tx.QueryRowContext(ctx, `
		SELECT id, api_token_id, user_id, operation, max_output_tokens,
			reserved_output_tokens, status, provider, channel_id, model,
			input_tokens, output_tokens, total_tokens, created_at, expires_at, settled_at
		FROM usage_records
		WHERE id = ?
	`, id)
	var stored storedUsage
	var maxOutput sql.NullInt64
	if err := row.Scan(
		&stored.reservation.ID,
		&stored.reservation.TokenID,
		&stored.reservation.UserID,
		&stored.reservation.Operation,
		&maxOutput,
		&stored.reservation.ReservedOutputTokens,
		&stored.status,
		&stored.provider,
		&stored.channelID,
		&stored.model,
		&stored.inputTokens,
		&stored.outputTokens,
		&stored.totalTokens,
		&stored.reservation.CreatedAt,
		&stored.reservation.ExpiresAt,
		&stored.settledAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storedUsage{}, usage.ErrReservationNotFound
		}
		return storedUsage{}, fmt.Errorf("read usage reservation: %w", err)
	}
	if maxOutput.Valid {
		value := maxOutput.Int64
		stored.reservation.MaxOutputTokens = &value
	}
	stored.reservation.CreatedAt = stored.reservation.CreatedAt.UTC()
	stored.reservation.ExpiresAt = stored.reservation.ExpiresAt.UTC()
	return stored, nil
}

// record 把已结算的内部快照转换为公开用量记录。
func (s storedUsage) record() (usage.Record, error) {
	// 只有状态约束完整的已结算记录才允许转换。
	if s.status != usage.StatusSettled ||
		!s.provider.Valid || !s.channelID.Valid || !s.model.Valid ||
		!s.inputTokens.Valid || !s.outputTokens.Valid || !s.totalTokens.Valid || !s.settledAt.Valid {
		return usage.Record{}, usage.ErrSettlementConflict
	}
	return usage.Record{
		ID:         s.reservation.ID,
		APITokenID: s.reservation.TokenID,
		UserID:     s.reservation.UserID,
		Operation:  s.reservation.Operation,
		Provider:   provider.Kind(s.provider.String),
		ChannelID:  s.channelID.String,
		Model:      s.model.String,
		Metrics: usage.Metrics{
			InputTokens:  s.inputTokens.Int64,
			OutputTokens: s.outputTokens.Int64,
			TotalTokens:  s.totalTokens.Int64,
		},
		SettledAt: s.settledAt.Time.UTC(),
	}, nil
}

// sameReservation 比较调用方快照与数据库冻结的全部预留字段。
func sameReservation(left, right usage.Reservation) bool {
	// 指针值按语义比较，避免依赖内存地址。
	return left.ID == right.ID &&
		left.TokenID == right.TokenID &&
		left.UserID == right.UserID &&
		left.Operation == right.Operation &&
		sameOptionalInt64(left.MaxOutputTokens, right.MaxOutputTokens) &&
		left.ReservedOutputTokens == right.ReservedOutputTokens &&
		left.CreatedAt.Equal(right.CreatedAt) &&
		left.ExpiresAt.Equal(right.ExpiresAt)
}

// sameOptionalInt64 比较两个可选整数的空值和值语义。
func sameOptionalInt64(left, right *int64) bool {
	// 任一为空时只有同时为空才相等。
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// sameSettlementInput 判断幂等重试是否携带完全相同的最终结算内容。
func sameSettlementInput(record usage.Record, input usage.SettlementInput) bool {
	// 时间由首次结算决定，不属于调用方内容比较的一部分。
	return record.Provider == input.Provider &&
		record.ChannelID == input.ChannelID &&
		record.Model == input.Model &&
		record.Metrics == input.Metrics
}

// ListSettledUsage 按可选筛选条件返回最近成功结算的用量。
func (s *Store) ListSettledUsage(ctx context.Context, options usage.ListOptions) ([]usage.Record, error) {
	// 1. 固定查询只暴露已结算状态，筛选值始终通过绑定参数传递。
	query := `
		SELECT id, api_token_id, user_id, operation, provider, channel_id, model,
			input_tokens, output_tokens, total_tokens, settled_at
		FROM usage_records
		WHERE status = ?
	`
	arguments := []any{usage.StatusSettled}
	if strings.TrimSpace(options.UserID) != "" {
		query += " AND user_id = ?"
		arguments = append(arguments, strings.TrimSpace(options.UserID))
	}
	if strings.TrimSpace(options.APITokenID) != "" {
		query += " AND api_token_id = ?"
		arguments = append(arguments, strings.TrimSpace(options.APITokenID))
	}
	query += " ORDER BY settled_at DESC, id DESC LIMIT ?"
	arguments = append(arguments, options.Limit)

	// 2. 逐行扫描领域记录并保持空结果为非 nil 切片。
	rows, err := s.db.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("query settled usage: %w", err)
	}
	defer rows.Close()
	records := make([]usage.Record, 0)
	for rows.Next() {
		var record usage.Record
		if err := rows.Scan(
			&record.ID,
			&record.APITokenID,
			&record.UserID,
			&record.Operation,
			&record.Provider,
			&record.ChannelID,
			&record.Model,
			&record.Metrics.InputTokens,
			&record.Metrics.OutputTokens,
			&record.Metrics.TotalTokens,
			&record.SettledAt,
		); err != nil {
			return nil, fmt.Errorf("scan settled usage: %w", err)
		}
		record.SettledAt = record.SettledAt.UTC()
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate settled usage: %w", err)
	}
	return records, nil
}
