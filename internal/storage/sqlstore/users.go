package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"aster-gateway/internal/identity"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// userColumns 统一用户查询字段顺序，必须与 scanUser 的扫描顺序保持一致。
const userColumns = "id, email, password_hash, role, status, created_at, updated_at"

// CreateUser 插入用户并重新读取数据库生成的时间字段。
func (s *Store) CreateUser(ctx context.Context, user identity.User) (identity.User, error) {
	// 1. 尝试插入完整身份字段，时间由数据库生成。
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO users (id, email, password_hash, role, status)
		VALUES (?, ?, ?, ?, ?)
	`, user.ID, user.Email, user.PasswordHash, user.Role, user.Status)
	if err != nil {
		// 2. 将 SQLite 唯一约束转换为稳定的邮箱冲突领域错误。
		var sqliteErr *sqlite.Error
		if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
			return identity.User{}, identity.ErrEmailConflict
		}
		return identity.User{}, fmt.Errorf("insert user: %w", err)
	}
	// 3. 使用统一扫描路径返回数据库中的最终实体。
	return s.UserByID(ctx, user.ID)
}

// CreateBootstrapAdmin 仅在用户表为空时通过单条条件插入原子创建首位管理员。
func (s *Store) CreateBootstrapAdmin(ctx context.Context, user identity.User) (identity.User, bool, error) {
	// 1. 在同一条 INSERT 中判断空表并写入，避免多个进程先后 Count 产生竞态。
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO users (id, email, password_hash, role, status)
		SELECT ?, ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM users)
	`, user.ID, user.Email, user.PasswordHash, user.Role, user.Status)
	if err != nil {
		return identity.User{}, false, fmt.Errorf("insert bootstrap administrator: %w", err)
	}
	// 2. 未插入表示其他启动实例或既有数据已经占据首位用户。
	affected, err := result.RowsAffected()
	if err != nil {
		return identity.User{}, false, fmt.Errorf("read bootstrap administrator count: %w", err)
	}
	if affected == 0 {
		return identity.User{}, false, nil
	}
	// 3. 只有本次实际插入时才读取数据库生成的时间字段。
	created, err := s.UserByID(ctx, user.ID)
	if err != nil {
		return identity.User{}, false, err
	}
	return created, true, nil
}

// UserByEmail 根据大小写不敏感的规范化邮箱查询用户。
func (s *Store) UserByEmail(ctx context.Context, email string) (identity.User, error) {
	// 列字段顺序由 userColumns 与 scanUser 共同约束。
	row := s.db.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE email = ?", email)
	return scanUser(row)
}

// UserByID 根据稳定用户 ID 查询单个用户。
func (s *Store) UserByID(ctx context.Context, id string) (identity.User, error) {
	// 使用参数绑定避免 ID 进入 SQL 文本。
	row := s.db.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE id = ?", id)
	return scanUser(row)
}

// ListUsers 按创建时间和 ID 稳定排序返回全部用户。
func (s *Store) ListUsers(ctx context.Context) ([]identity.User, error) {
	// 1. 执行稳定排序查询，避免管理端列表顺序随机变化。
	rows, err := s.db.QueryContext(ctx, "SELECT "+userColumns+" FROM users ORDER BY created_at ASC, id ASC")
	if err != nil {
		return nil, fmt.Errorf("query users: %w", err)
	}
	defer rows.Close()

	// 2. 初始化空切片，确保 JSON 编码为空数组而不是 null。
	users := make([]identity.User, 0)
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate users: %w", err)
	}
	// 3. 返回已经完整扫描的用户列表。
	return users, nil
}

// CountUsers 返回后台用户总数。
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	// count 保存数据库聚合查询结果。
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&count); err != nil {
		return 0, fmt.Errorf("count users: %w", err)
	}
	return count, nil
}

// UpdateUserStatus 更新指定用户状态和更新时间。
func (s *Store) UpdateUserStatus(ctx context.Context, id string, status identity.Status) (identity.User, error) {
	// 1. 使用单条更新语句写入状态和数据库时间。
	result, err := s.db.ExecContext(ctx, `
		UPDATE users
		SET status = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, status, id)
	if err != nil {
		return identity.User{}, fmt.Errorf("update user status: %w", err)
	}
	// 2. 根据受影响行数区分成功和用户不存在。
	affected, err := result.RowsAffected()
	if err != nil {
		return identity.User{}, fmt.Errorf("read updated user count: %w", err)
	}
	if affected == 0 {
		return identity.User{}, identity.ErrUserNotFound
	}
	// 3. 重新读取并返回最新实体。
	return s.UserByID(ctx, id)
}

// scanner 抽象 sql.Row 和 sql.Rows 共有的 Scan 方法。
type scanner interface {
	// Scan 按查询列顺序把值写入目标指针。
	Scan(...any) error
}

// scanUser 按 userColumns 的固定顺序扫描用户实体并转换未找到错误。
func scanUser(source scanner) (identity.User, error) {
	// user 接收数据库返回的全部内部字段。
	var user identity.User
	if err := source.Scan(
		&user.ID,
		&user.Email,
		&user.PasswordHash,
		&user.Role,
		&user.Status,
		&user.CreatedAt,
		&user.UpdatedAt,
	); err != nil {
		// 将 database/sql 未找到错误转换为身份领域错误。
		if errors.Is(err, sql.ErrNoRows) {
			return identity.User{}, identity.ErrUserNotFound
		}
		return identity.User{}, fmt.Errorf("scan user: %w", err)
	}
	// 只有所有字段成功扫描后才返回实体。
	return user, nil
}
