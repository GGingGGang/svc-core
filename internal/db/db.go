// Package db wires up the database/sql connection pool used by internal/repo.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/GGingGGang/svc-core/internal/config"
)

// Connect opens the MySQL connection pool and verifies it is reachable.
func Connect(ctx context.Context, cfg config.Config) (*sql.DB, error) {
	return connect(ctx, cfg, false)
}

func connect(ctx context.Context, cfg config.Config, multiStatements bool) (*sql.DB, error) {
	sqlDB, err := sql.Open("mysql", dsn(cfg, multiStatements))
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	sqlDB.SetMaxOpenConns(10)
	sqlDB.SetMaxIdleConns(5)
	sqlDB.SetConnMaxLifetime(5 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping db: %w", err)
	}

	return sqlDB, nil
}

func dsn(cfg config.Config, multiStatements bool) string {
	tls := "false"
	if cfg.DBTLS {
		tls = "skip-verify"
	}
	// loc selects how the driver decodes clock values. MySQL also needs a UTC
	// session for TIMESTAMP conversions and CURRENT_TIMESTAMP defaults.
	return fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&loc=UTC&time_zone=%s&tls=%s&multiStatements=%t",
		cfg.DBUser, cfg.DBPassword, cfg.DBHost, cfg.DBPort, cfg.DBName, url.QueryEscape("'+00:00'"), tls, multiStatements)
}
