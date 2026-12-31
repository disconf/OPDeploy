package store

import (
	"fmt"
	"os"
	"path/filepath"

	"opdeploy/internal/config"
	"opdeploy/internal/model"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动，无 CGO 依赖，适配笔记本单二进制分发
	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func Open(cfg config.Config) (*gorm.DB, error) {
	var dialector gorm.Dialector
	switch cfg.DBDriver {
	case "mysql":
		dialector = mysql.Open(cfg.DatabaseDSN)
	default:
		dsn := cfg.DatabaseDSN
		if dsn == "" {
			dsn = "./data/opdeploy.db"
		}
		if dsn != ":memory:" && dsn != "file::memory:?cache=shared" {
			if err := os.MkdirAll(filepath.Dir(dsn), 0o755); err != nil {
				return nil, err
			}
		}
		dialector = &sqlite.Dialector{DSN: dsn, DriverName: "sqlite"}
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := db.AutoMigrate(
		&model.Template{}, &model.LLMSetting{},
		&model.Workspace{}, &model.ChatMessage{},
		&model.Plan{}, &model.Task{}, &model.Service{}, &model.Bundle{},
		&model.Artifact{}, &model.Host{}, &model.Certificate{}, &model.AuditLog{},
	); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return db, nil
}

func Audit(db *gorm.DB, action, target, role, env, result, detail string) {
	_ = db.Create(&model.AuditLog{
		Action: action, Target: target, Role: role, Env: env, Result: result, Detail: detail,
	}).Error
}
