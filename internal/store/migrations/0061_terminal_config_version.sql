-- +goose Up
-- 客户机配置版本：单台编辑/移动/重编址递增。启动在落盘建盘前用行锁核对版本，
-- 避免跨实例清理提交后仍按旧配置重新导出磁盘。
ALTER TABLE terminals ADD COLUMN config_version INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE terminals DROP COLUMN config_version;
