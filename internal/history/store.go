package history

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	_ "modernc.org/sqlite"
)

// MigrationRecord 迁移历史记录
type MigrationRecord struct {
	ID              int64           `json:"id"`
	StartTime       string          `json:"startTime"`
	EndTime         string          `json:"endTime"`
	Duration        string          `json:"duration"`
	SourceType      string          `json:"sourceType"`
	SourceHost      string          `json:"sourceHost"`
	SourceDB        string          `json:"sourceDB"`
	TargetType      string          `json:"targetType"`
	TargetHost      string          `json:"targetHost"`
	TargetDB        string          `json:"targetDB"`
	TablesTotal     int             `json:"tablesTotal"`
	TablesSuccess   int             `json:"tablesSuccess"`
	TablesFailed    int             `json:"tablesFailed"`
	TablesCancelled int             `json:"tablesCancelled"`
	TotalRows       int64           `json:"totalRows"`
	Status          string          `json:"status"` // "success", "failed", "partial"
	TableDetails    json.RawMessage `json:"tableDetails,omitempty"`
	Backups         json.RawMessage `json:"backups,omitempty"`
	CreatedAt       string          `json:"createdAt"`
}

// Store 迁移历史存储
type Store struct {
	db *sql.DB
}

// NewStore 创建历史记录存储（使用用户数据目录下的 SQLite 文件）
func NewStore() (*Store, error) {
	// 获取用户数据目录
	dataDir, err := os.UserConfigDir()
	if err != nil {
		dataDir = os.TempDir()
	}
	appDir := filepath.Join(dataDir, "DBBridge")
	if err := os.MkdirAll(appDir, 0700); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}
	if err := os.Chmod(appDir, 0700); err != nil {
		return nil, fmt.Errorf("设置数据目录权限失败: %w", err)
	}

	dbPath := filepath.Join(appDir, "history.db")
	// WAL + busy_timeout：降低并发读写冲突导致的 SQLITE_BUSY
	db, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("打开历史数据库失败: %w", err)
	}

	// 初始化表结构
	if err := initSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	// 历史记录包含数据库主机与库名等环境信息，仅允许当前用户读取。
	if err := os.Chmod(dbPath, 0600); err != nil {
		db.Close()
		return nil, fmt.Errorf("设置历史数据库权限失败: %w", err)
	}

	return &Store{db: db}, nil
}

func initSchema(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS migration_records (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		start_time TEXT NOT NULL,
		end_time TEXT NOT NULL,
		duration TEXT NOT NULL,
		source_type TEXT NOT NULL,
		source_host TEXT NOT NULL,
		source_db TEXT NOT NULL,
		target_type TEXT NOT NULL,
		target_host TEXT NOT NULL,
		target_db TEXT NOT NULL,
		tables_total INTEGER NOT NULL DEFAULT 0,
		tables_success INTEGER NOT NULL DEFAULT 0,
		tables_failed INTEGER NOT NULL DEFAULT 0,
		tables_cancelled INTEGER NOT NULL DEFAULT 0,
		total_rows INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'unknown',
		table_details TEXT,
		backups TEXT,
		created_at TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_migration_created ON migration_records(created_at DESC);
	CREATE TABLE IF NOT EXISTS backup_audit_records (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		action TEXT NOT NULL,
		database_type TEXT NOT NULL,
		host TEXT NOT NULL,
		database_name TEXT NOT NULL,
		backup_name TEXT NOT NULL,
		status TEXT NOT NULL,
		details TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_backup_audit_created ON backup_audit_records(created_at DESC);
	`
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	return ensureColumn(db, "tables_cancelled", "INTEGER NOT NULL DEFAULT 0")
}

func ensureColumn(db *sql.DB, column, definition string) error {
	rows, err := db.Query("PRAGMA table_info(migration_records)")
	if err != nil {
		return fmt.Errorf("检查迁移历史表结构失败: %w", err)
	}
	found := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return fmt.Errorf("读取迁移历史表结构失败: %w", err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if found {
		return nil
	}
	if _, err := db.Exec("ALTER TABLE migration_records ADD COLUMN " + column + " " + definition); err != nil {
		return fmt.Errorf("升级迁移历史表结构失败（%s）: %w", column, err)
	}
	return nil
}

// SaveRecord 保存一条迁移记录
func (s *Store) SaveRecord(record MigrationRecord) error {
	if record.CreatedAt == "" {
		record.CreatedAt = time.Now().Format("2006-01-02 15:04:05")
	}
	tableDetails, _ := json.Marshal(record.TableDetails)
	backups, _ := json.Marshal(record.Backups)

	// 如果 JSON 是 null，存空字符串
	tdStr := string(tableDetails)
	if tdStr == "null" {
		tdStr = ""
	}
	bkStr := string(backups)
	if bkStr == "null" {
		bkStr = ""
	}

	_, err := s.db.Exec(`
		INSERT INTO migration_records
		(start_time, end_time, duration, source_type, source_host, source_db,
		 target_type, target_host, target_db, tables_total, tables_success,
		 tables_failed, tables_cancelled, total_rows, status, table_details, backups, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		record.StartTime, record.EndTime, record.Duration,
		record.SourceType, record.SourceHost, record.SourceDB,
		record.TargetType, record.TargetHost, record.TargetDB,
		record.TablesTotal, record.TablesSuccess, record.TablesFailed, record.TablesCancelled,
		record.TotalRows, record.Status, tdStr, bkStr, record.CreatedAt,
	)
	return err
}

// GetRecords 获取所有迁移记录（按时间倒序）
func (s *Store) GetRecords() ([]MigrationRecord, error) {
	rows, err := s.db.Query(`
		SELECT id, start_time, end_time, duration, source_type, source_host, source_db,
		       target_type, target_host, target_db, tables_total, tables_success,
		       tables_failed, tables_cancelled, total_rows, status, table_details, backups, created_at
		FROM migration_records
		ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []MigrationRecord
	for rows.Next() {
		var r MigrationRecord
		var tableDetails, backups sql.NullString
		err := rows.Scan(
			&r.ID, &r.StartTime, &r.EndTime, &r.Duration,
			&r.SourceType, &r.SourceHost, &r.SourceDB,
			&r.TargetType, &r.TargetHost, &r.TargetDB,
			&r.TablesTotal, &r.TablesSuccess, &r.TablesFailed, &r.TablesCancelled,
			&r.TotalRows, &r.Status, &tableDetails, &backups, &r.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("读取迁移记录失败: %w", err)
		}
		if tableDetails.Valid && tableDetails.String != "" {
			r.TableDetails = json.RawMessage(tableDetails.String)
		}
		if backups.Valid && backups.String != "" {
			r.Backups = json.RawMessage(backups.String)
		}
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历迁移记录失败: %w", err)
	}
	return records, nil
}

// DeleteRecord 删除一条记录
func (s *Store) DeleteRecord(id int64) error {
	_, err := s.db.Exec("DELETE FROM migration_records WHERE id = ?", id)
	return err
}

// Close 关闭存储
func (s *Store) Close() error {
	return s.db.Close()
}

// BackupAuditRecord records a backup restore or deletion without storing credentials.
type BackupAuditRecord struct {
	ID           int64  `json:"id"`
	Action       string `json:"action"`
	DatabaseType string `json:"databaseType"`
	Host         string `json:"host"`
	Database     string `json:"database"`
	BackupName   string `json:"backupName"`
	Status       string `json:"status"`
	Details      string `json:"details,omitempty"`
	CreatedAt    string `json:"createdAt"`
}

const (
	backupAuditMaxRecords = 2000
	backupAuditMinRecent  = 200
	backupAuditMaxAgeDays = 180
	backupAuditMaxDetails = 4096
)

var (
	backupAuditCredentialPattern  = regexp.MustCompile(`(?i)(["']?(?:password|passwd|pwd|token|secret|api[_-]?key)["']?\s*[:=]\s*["']?)[^"'&\s,;]+`)
	backupAuditURLUserInfoPattern = regexp.MustCompile(`(?i)(://[^:/@\s]+:)[^@/\s]+@`)
)

// redactBackupAuditText removes common credential forms from audit text and bounds its size.
func redactBackupAuditText(value string) string {
	value = backupAuditCredentialPattern.ReplaceAllString(value, "${1}[REDACTED]")
	value = backupAuditURLUserInfoPattern.ReplaceAllString(value, "${1}[REDACTED]@")
	runes := []rune(value)
	if len(runes) > backupAuditMaxDetails {
		value = string(runes[:backupAuditMaxDetails]) + "…"
	}
	return value
}

// SaveBackupAudit persists one backup operation audit event and applies bounded retention.
func (s *Store) SaveBackupAudit(record BackupAuditRecord) error {
	if record.CreatedAt == "" {
		record.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	record.Host = redactBackupAuditText(record.Host)
	record.Details = redactBackupAuditText(record.Details)

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始保存备份操作审计失败: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`
		INSERT INTO backup_audit_records
		(action, database_type, host, database_name, backup_name, status, details, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, record.Action, record.DatabaseType, record.Host, record.Database, record.BackupName,
		record.Status, record.Details, record.CreatedAt); err != nil {
		return fmt.Errorf("保存备份操作审计失败: %w", err)
	}

	// Always enforce the hard cap. Age-based cleanup retains at least the newest 200
	// entries so clock skew or imported timestamps cannot erase the recent audit trail.
	if _, err := tx.Exec(`
		DELETE FROM backup_audit_records
		WHERE id NOT IN (
			SELECT id FROM backup_audit_records ORDER BY id DESC LIMIT ?
		)
		OR (
			datetime(created_at) < datetime('now', ?)
			AND id NOT IN (
				SELECT id FROM backup_audit_records ORDER BY id DESC LIMIT ?
			)
		)
	`, backupAuditMaxRecords, fmt.Sprintf("-%d days", backupAuditMaxAgeDays), backupAuditMinRecent); err != nil {
		return fmt.Errorf("清理过期备份操作审计失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交备份操作审计失败: %w", err)
	}
	return nil
}

// GetBackupAudit returns the newest audit events, bounded to prevent unbounded UI responses.
func (s *Store) GetBackupAudit(limit int) ([]BackupAuditRecord, error) {
	return s.QueryBackupAudit("", "", limit)
}

// QueryBackupAudit filters audit records using exact action/status matches.
func (s *Store) QueryBackupAudit(action, status string, limit int) ([]BackupAuditRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := `
		SELECT id, action, database_type, host, database_name, backup_name, status, details, created_at
		FROM backup_audit_records
		WHERE (? = '' OR action = ?) AND (? = '' OR status = ?)
		ORDER BY id DESC LIMIT ?
	`
	rows, err := s.db.Query(query, action, action, status, status, limit)
	if err != nil {
		return nil, fmt.Errorf("读取备份操作审计失败: %w", err)
	}
	defer rows.Close()
	records := make([]BackupAuditRecord, 0)
	for rows.Next() {
		var record BackupAuditRecord
		if err := rows.Scan(&record.ID, &record.Action, &record.DatabaseType, &record.Host,
			&record.Database, &record.BackupName, &record.Status, &record.Details, &record.CreatedAt); err != nil {
			return nil, fmt.Errorf("读取备份操作审计失败: %w", err)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历备份操作审计失败: %w", err)
	}
	return records, nil
}

// DeleteAllBackupAudit removes audit records only after an explicit user request.
func (s *Store) DeleteAllBackupAudit() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始清理备份操作审计失败: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM backup_audit_records"); err != nil {
		return fmt.Errorf("清理备份操作审计失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交备份操作审计清理失败: %w", err)
	}
	return nil
}
