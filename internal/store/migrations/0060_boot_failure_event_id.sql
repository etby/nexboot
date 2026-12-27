-- +goose Up
-- 每次开机失败生成一个不可复用的事件 ID；管理员确认的是他看到的那一次故障，
-- 确认期间出现新故障时旧确认必须失效（时间戳可能相同或被回拨）。
ALTER TABLE boot_failures ADD COLUMN event_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE boot_failures DROP COLUMN event_id;
