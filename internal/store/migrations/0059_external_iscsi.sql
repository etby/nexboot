-- +goose Up
-- +goose NO TRANSACTION
-- SQLite 不支持修改列的 NOT NULL 与外键，只能重建 groups 表。外部分组的系统三元组写 NULL，
-- 并按 boot_mode 区分启动来源；存量分组一律落为 local。
PRAGMA foreign_keys=OFF;

BEGIN;
CREATE TABLE groups_new (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  is_default BOOLEAN NOT NULL DEFAULT FALSE,
  start_ip TEXT NOT NULL,
  client_max INTEGER NOT NULL CHECK (client_max > 0),
  gateway TEXT NOT NULL,
  netmask TEXT NOT NULL,
  dns1 TEXT NOT NULL DEFAULT '',
  dns2 TEXT NOT NULL DEFAULT '',
  system_image_id TEXT REFERENCES images(id) ON DELETE RESTRICT,
  system_config_id TEXT REFERENCES configs(id) ON DELETE RESTRICT,
  system_reduction_id TEXT REFERENCES reductions(id) ON DELETE RESTRICT,
  storage_server_id TEXT REFERENCES servers(id),
  boot_mode TEXT NOT NULL DEFAULT 'local' CHECK (boot_mode IN ('local','external'))
);
INSERT INTO groups_new (id, name, is_default, start_ip, client_max, gateway, netmask, dns1, dns2,
  system_image_id, system_config_id, system_reduction_id, storage_server_id, boot_mode)
  SELECT id, name, is_default, start_ip, client_max, gateway, netmask, dns1, dns2,
    system_image_id, system_config_id, system_reduction_id, storage_server_id, 'local'
  FROM groups;
DROP TABLE groups;
ALTER TABLE groups_new RENAME TO groups;
CREATE UNIQUE INDEX one_default_group ON groups (is_default) WHERE is_default;

CREATE TABLE external_iscsi_disks (
  terminal_id TEXT PRIMARY KEY REFERENCES terminals(id) ON DELETE CASCADE,
  portal TEXT NOT NULL,
  target_iqn TEXT NOT NULL,
  lun INTEGER NOT NULL CHECK (lun >= 0 AND lun <= 255),
  updated_at TEXT NOT NULL,
  UNIQUE (portal, target_iqn, lun)
);
COMMIT;

PRAGMA foreign_keys=ON;
PRAGMA foreign_key_check;

-- +goose Down
-- +goose NO TRANSACTION
-- 回退前一并丢弃外部分组及其客户机：系统三元组要恢复为 NOT NULL，这些行没有本地镜像可填。
PRAGMA foreign_keys=OFF;

BEGIN;
DROP TABLE external_iscsi_disks;
DELETE FROM terminals WHERE group_id IN (SELECT id FROM groups WHERE boot_mode = 'external');
DELETE FROM groups WHERE boot_mode = 'external';
CREATE TABLE groups_old (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  is_default BOOLEAN NOT NULL DEFAULT FALSE,
  start_ip TEXT NOT NULL,
  client_max INTEGER NOT NULL CHECK (client_max > 0),
  gateway TEXT NOT NULL,
  netmask TEXT NOT NULL,
  dns1 TEXT NOT NULL DEFAULT '',
  dns2 TEXT NOT NULL DEFAULT '',
  system_image_id TEXT NOT NULL REFERENCES images(id) ON DELETE RESTRICT,
  system_config_id TEXT NOT NULL REFERENCES configs(id) ON DELETE RESTRICT,
  system_reduction_id TEXT NOT NULL REFERENCES reductions(id) ON DELETE RESTRICT,
  storage_server_id TEXT REFERENCES servers(id)
);
INSERT INTO groups_old (id, name, is_default, start_ip, client_max, gateway, netmask, dns1, dns2,
  system_image_id, system_config_id, system_reduction_id, storage_server_id)
  SELECT id, name, is_default, start_ip, client_max, gateway, netmask, dns1, dns2,
    system_image_id, system_config_id, system_reduction_id, storage_server_id
  FROM groups;
DROP TABLE groups;
ALTER TABLE groups_old RENAME TO groups;
CREATE UNIQUE INDEX one_default_group ON groups (is_default) WHERE is_default;
COMMIT;

PRAGMA foreign_keys=ON;
PRAGMA foreign_key_check;
