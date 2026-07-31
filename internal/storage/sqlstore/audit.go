package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"aster-gateway/internal/audit"
)

// AppendAuditEvent 向审计表追加一条完整事件，不提供更新或删除能力。
func (s *Store) AppendAuditEvent(ctx context.Context, event audit.Event) error {
	// 1. 空字符串通过 NULLIF 保存为空值，使查询响应与领域可选字段一致。
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_events (
			id, request_id, actor_user_id, api_token_id, action, outcome,
			subject_type, subject_id, source_ip, http_status, created_at
		)
		VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?)
	`,
		event.ID,
		event.RequestID,
		event.ActorUserID,
		event.APITokenID,
		event.Action,
		event.Outcome,
		event.SubjectType,
		event.SubjectID,
		event.SourceIP,
		event.HTTPStatus,
		event.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert audit event: %w", err)
	}
	return nil
}

// ListAuditEvents 按参数化筛选条件和稳定倒序返回审计事件。
func (s *Store) ListAuditEvents(ctx context.Context, options audit.ListOptions) ([]audit.Event, error) {
	// 1. 查询片段仅由服务端固定字段构造，所有请求值都使用占位参数。
	query := `
		SELECT id, request_id, actor_user_id, api_token_id, action, outcome,
			subject_type, subject_id, source_ip, http_status, created_at
		FROM audit_events
		WHERE 1 = 1
	`
	args := make([]any, 0, 5)
	if options.Action != "" {
		query += " AND action = ?"
		args = append(args, options.Action)
	}
	if options.Outcome != "" {
		query += " AND outcome = ?"
		args = append(args, options.Outcome)
	}
	if options.ActorUserID != "" {
		query += " AND actor_user_id = ?"
		args = append(args, options.ActorUserID)
	}
	if options.APITokenID != "" {
		query += " AND api_token_id = ?"
		args = append(args, options.APITokenID)
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, options.Limit)

	// 2. 执行只读查询并逐行恢复领域可选字段。
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query audit events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	events := make([]audit.Event, 0)
	for rows.Next() {
		event, err := scanAuditEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audit events: %w", err)
	}
	return events, nil
}

// scanAuditEvent 从固定列顺序恢复一条审计事件。
func scanAuditEvent(source scanner) (audit.Event, error) {
	// nullable 字段先使用 SQL 包装类型接收，再转换为空字符串语义。
	var event audit.Event
	var actorUserID sql.NullString
	var apiTokenID sql.NullString
	var subjectType sql.NullString
	var subjectID sql.NullString
	if err := source.Scan(
		&event.ID,
		&event.RequestID,
		&actorUserID,
		&apiTokenID,
		&event.Action,
		&event.Outcome,
		&subjectType,
		&subjectID,
		&event.SourceIP,
		&event.HTTPStatus,
		&event.CreatedAt,
	); err != nil {
		return audit.Event{}, fmt.Errorf("scan audit event: %w", err)
	}
	event.ActorUserID = strings.TrimSpace(actorUserID.String)
	event.APITokenID = strings.TrimSpace(apiTokenID.String)
	event.SubjectType = strings.TrimSpace(subjectType.String)
	event.SubjectID = strings.TrimSpace(subjectID.String)
	return event, nil
}
