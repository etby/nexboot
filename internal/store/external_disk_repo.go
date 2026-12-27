package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/tianwei/diskless/internal/domain"
	"modernc.org/sqlite"
)

// externalISCSIDiskRepository 读写 external_iscsi_disks。这张表以 terminal_id 为主键，
// 与通用仓储假设的 id 列不同，所以单独实现。
type externalISCSIDiskRepository struct {
	q       queryer
	dialect string
}

const externalDiskColumns = "terminal_id, portal, target_iqn, lun, updated_at"

func (r externalISCSIDiskRepository) placeholder(n int) string {
	if r.dialect == "postgres" {
		return "$" + itoa(n)
	}
	return "?"
}

func (r externalISCSIDiskRepository) GetByTerminal(ctx context.Context, terminalID string) (domain.ExternalISCSIDisk, error) {
	row := r.q.QueryRowContext(ctx,
		"SELECT "+externalDiskColumns+" FROM external_iscsi_disks WHERE terminal_id = "+r.placeholder(1), terminalID)
	v, err := scanExternalDisk(row)
	return scanOne(v, err, "external_iscsi_disks", terminalID)
}

func (r externalISCSIDiskRepository) List(ctx context.Context) ([]domain.ExternalISCSIDisk, error) {
	rows, err := r.q.QueryContext(ctx,
		"SELECT "+externalDiskColumns+" FROM external_iscsi_disks ORDER BY terminal_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ExternalISCSIDisk
	for rows.Next() {
		v, err := scanExternalDisk(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (r externalISCSIDiskRepository) Upsert(ctx context.Context, v domain.ExternalISCSIDisk) error {
	_, err := r.q.ExecContext(ctx,
		"INSERT INTO external_iscsi_disks ("+externalDiskColumns+") VALUES ("+r.placeholders(1, 5)+
			") ON CONFLICT(terminal_id) DO UPDATE SET portal = excluded.portal, target_iqn = excluded.target_iqn, lun = excluded.lun, updated_at = excluded.updated_at",
		v.TerminalID, v.Portal, v.TargetIQN, v.LUN, timeValue(v.UpdatedAt))
	return err
}

func (r externalISCSIDiskRepository) Delete(ctx context.Context, terminalID string) error {
	_, err := r.q.ExecContext(ctx,
		"DELETE FROM external_iscsi_disks WHERE terminal_id = "+r.placeholder(1), terminalID)
	return err
}

func (r externalISCSIDiskRepository) placeholders(start, n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = r.placeholder(start + i)
	}
	return strings.Join(out, ",")
}

func scanExternalDisk(s rowScanner) (domain.ExternalISCSIDisk, error) {
	var v domain.ExternalISCSIDisk
	var updatedAt string
	if err := s.Scan(&v.TerminalID, &v.Portal, &v.TargetIQN, &v.LUN, &updatedAt); err != nil {
		return v, err
	}
	t, err := parseTime(updatedAt)
	if err != nil {
		return v, err
	}
	v.UpdatedAt = t
	return v, nil
}

// IsUniqueViolation 判断写入是否撞上唯一约束。并发重复绑定要靠索引兜底，服务层再把错误翻成 409。
// 先看驱动的结构化错误码（SQLite 2067 唯一约束、1555 主键；PostgreSQL 23505），
// 错误文本只作为驱动包装后类型信息丢失时的兜底。
func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() {
		case 1555, 2067: // SQLITE_CONSTRAINT_PRIMARYKEY / SQLITE_CONSTRAINT_UNIQUE
			return true
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "duplicate key value violates unique constraint") ||
		strings.Contains(msg, "sqlstate 23505") ||
		strings.Contains(msg, "constraint failed: unique")
}

// itoa 是 strconv.Itoa 的小包装，避免为了一个占位符再拉一个导入。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
