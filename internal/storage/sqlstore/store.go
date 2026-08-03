// Package sqlstore 使用 database/sql 实现用户、令牌和服务商渠道持久化及迁移。
package sqlstore

import (
	"context"
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// Options 描述数据库连接池初始化参数。
type Options struct {
	// Driver 是 database/sql 注册的驱动名称。
	Driver string
	// DSN 是驱动使用的连接字符串。
	DSN string
	// MaxOpenConns 限制连接池最大打开连接数。
	MaxOpenConns int
	// MaxIdleConns 限制连接池最大空闲连接数。
	MaxIdleConns int
}

// Store 持有应用共享的 SQL 连接池并实现各领域仓储接口。
type Store struct {
	// db 是经过连通性验证的 database/sql 连接池。
	db *sql.DB
}

// Open 创建、配置并验证数据库连接池。
func Open(ctx context.Context, options Options) (*Store, error) {
	// 1. 根据驱动和 DSN 创建惰性连接池。
	db, err := sql.Open(options.Driver, options.DSN)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	// 2. 在首次使用前设置连接池容量约束。
	db.SetMaxOpenConns(options.MaxOpenConns)
	db.SetMaxIdleConns(options.MaxIdleConns)

	// 3. 主动 Ping，确保服务不会在数据库不可用时开始监听。
	store := &Store{db: db}
	if err := store.Ping(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	// 4. 仅返回已经验证可用的仓储实例。
	return store, nil
}

// Ping 验证连接池当前是否可以访问数据库。
func (s *Store) Ping(ctx context.Context) error {
	// 使用请求上下文，使就绪检查和启动取消能够及时终止。
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	return nil
}

// Stats 返回数据库连接池的瞬时容量与等待统计。
func (s *Store) Stats() sql.DBStats {
	// nil 仓储返回零值快照，避免诊断降级路径触发 panic。
	if s == nil || s.db == nil {
		return sql.DBStats{}
	}
	return s.db.Stats()
}

// Close 关闭连接池并等待正在使用的连接归还。
func (s *Store) Close() error {
	// 直接返回 database/sql 的关闭结果供启动层记录。
	return s.db.Close()
}
