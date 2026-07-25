package sqlstore

import (
	"context"
	"fmt"
	"testing"
)

func TestOpenPingAndMigrateAreIdempotent(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, Options{
		Driver:       "sqlite",
		DSN:          fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name()),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate() error = %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate() error = %v", err)
	}

	var count int
	if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != 3 {
		t.Fatalf("migration count = %d, want 3", count)
	}
	if _, err := store.db.ExecContext(ctx, "INSERT INTO system_metadata(key, value) VALUES (?, ?)", "schema", "ready"); err != nil {
		t.Fatalf("use system_metadata: %v", err)
	}
}

func TestOpenRejectsUnknownDriver(t *testing.T) {
	_, err := Open(context.Background(), Options{Driver: "missing", DSN: "unused", MaxOpenConns: 1})
	if err == nil {
		t.Fatal("Open() error = nil, want error")
	}
}
