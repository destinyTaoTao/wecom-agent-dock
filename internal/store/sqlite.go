package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/sessionkey"
	_ "modernc.org/sqlite"
)

type Store struct {
	db     *sql.DB
	readDB *sql.DB
}

type Project struct{ Alias, Repo, Branch, Dir string }

type Group struct {
	Allowlist      bool
	DefaultEnv     string
	Effort         string
	Projects       []Project // additional detached projects, in display order
	ChatID         string
	Name           string
	Enabled        bool
	Agent          string
	Model          string
	Role           string
	RepoAlias      string
	RepoOriginPath string
	Branch         string
	WorktreePath   string
	RelatedDirs    []string
	AllowedUsers   []string
	BlockedUsers   []string
	ContextHash    string
	Epoch          int64
	LastSyncAt     int64
	CreatedAt      int64
	UpdatedAt      int64
}

type Session struct {
	SessionKey                    string
	ChatID                        string
	UserID                        string
	Agent                         string
	ThreadID                      string
	ContextHash                   string
	TurnCount                     int64
	LastActiveAt                  int64
	ReportedInput, ReportedOutput int64 // Last cumulative CLI snapshot for this thread.
}

// AuditDetails stores bounded operational evidence, never tool arguments,
// credentials, raw tool results or CLI session identifiers.
type AuditDetails struct {
	NativeMode   string   `json:"native_mode,omitempty"`
	StreamID     string   `json:"stream_id,omitempty"`
	Effort       string   `json:"effort,omitempty"`
	QueueMS      int64    `json:"queue_ms,omitempty"`
	EngineMS     int64    `json:"engine_ms,omitempty"`
	DeliveryMS   int64    `json:"delivery_ms,omitempty"`
	CachedTokens int64    `json:"cached_tokens,omitempty"`
	Tools        []string `json:"tools,omitempty"`
	ToolCalls    int      `json:"tool_calls,omitempty"`
	ToolReturns  int      `json:"tool_returns,omitempty"`
	ToolFailures int      `json:"tool_failures,omitempty"`
	WarmHit      bool     `json:"warm_hit,omitempty"`
}

type AuditLog struct {
	Details      AuditDetails
	ID           int64
	BotName      string
	ChatID       string
	UserID       string
	MsgID        string
	Agent        string
	Model        string
	Prompt       string
	ReplyPreview string
	Status       string
	ErrorMsg     string
	DurationMS   int64
	InputTokens  int64
	OutputTokens int64
	CreatedAt    int64
}

type RecentReply struct {
	StreamID  string
	ChatID    string
	UserID    string
	Agent     string
	Model     string
	Role      string
	Question  string
	Answer    string
	CreatedAt int64
}

type FeedbackLog struct {
	EventKey  string
	StreamID  string
	ChatID    string
	Voter     string
	Rating    int // 1=like, 2=dislike, 3=cancel
	Reasons   []int
	Comment   string
	CreatedAt int64
}

type AgentStats struct {
	Agent         string `json:"agent"`
	TotalRequests int64  `json:"total_requests"`
	SuccessCount  int64  `json:"success_count"`
	ErrorCount    int64  `json:"error_count"`
	TimeoutCount  int64  `json:"timeout_count"`
	AvgDurationMS int64  `json:"avg_duration_ms"`
	P50DurationMS int64  `json:"p50_duration_ms"`
	P95DurationMS int64  `json:"p95_duration_ms"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
}

type StatsSummary struct {
	TotalRequests     int64        `json:"TotalRequests"`
	SuccessCount      int64        `json:"SuccessCount"`
	ErrorCount        int64        `json:"ErrorCount"`
	TimeoutCount      int64        `json:"TimeoutCount"`
	AvgDurationMS     int64        `json:"AvgDurationMS"`
	P50DurationMS     int64        `json:"P50DurationMS"`
	P95DurationMS     int64        `json:"P95DurationMS"`
	InputTokens       int64        `json:"InputTokens"`
	OutputTokens      int64        `json:"OutputTokens"`
	DraftCalls        int64        `json:"DraftCalls,omitempty"`
	DraftInputTokens  int64        `json:"DraftInputTokens,omitempty"`
	DraftOutputTokens int64        `json:"DraftOutputTokens,omitempty"`
	Likes             int64        `json:"Likes"`
	Dislikes          int64        `json:"Dislikes"`
	ActiveGroups      int64        `json:"ActiveGroups"`
	ActiveUsers       int64        `json:"ActiveUsers"`
	ByAgent           []AgentStats `json:"ByAgent,omitempty"`
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS groups (
	chat_id          TEXT PRIMARY KEY,
	name             TEXT NOT NULL DEFAULT '',
	enabled          INTEGER NOT NULL DEFAULT 0,
	agent            TEXT NOT NULL DEFAULT '',
	model            TEXT NOT NULL DEFAULT '',
	role             TEXT NOT NULL DEFAULT 'dev',
	repo_alias       TEXT NOT NULL DEFAULT '',
	repo_origin_path TEXT NOT NULL DEFAULT '',
	branch           TEXT NOT NULL DEFAULT '',
	worktree_path    TEXT NOT NULL DEFAULT '',
	related_dirs     TEXT NOT NULL DEFAULT '[]',
	allowed_users    TEXT NOT NULL DEFAULT '[]',
	blocked_users    TEXT NOT NULL DEFAULT '[]',
	context_hash     TEXT NOT NULL DEFAULT '',
	epoch            INTEGER NOT NULL DEFAULT 1,
	last_sync_at     INTEGER NOT NULL DEFAULT 0,
	created_at       INTEGER NOT NULL,
	updated_at       INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS group_options (
 chat_id TEXT PRIMARY KEY,
 allowlist INTEGER NOT NULL,
 projects TEXT NOT NULL,
 default_env TEXT NOT NULL DEFAULT '',
 effort TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS archived_reply_ids (
 stream_id TEXT PRIMARY KEY REFERENCES recent_replies(stream_id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS turn_recovery (
 session_key TEXT PRIMARY KEY,
 chat_id TEXT NOT NULL,
 user_id TEXT NOT NULL,
 answer TEXT NOT NULL,
 pending INTEGER NOT NULL,
 scope_hash TEXT NOT NULL DEFAULT '',
 updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_recovery_chat ON turn_recovery(chat_id);
CREATE INDEX IF NOT EXISTS idx_recovery_updated ON turn_recovery(updated_at);

CREATE TABLE IF NOT EXISTS sessions (
	session_key    TEXT PRIMARY KEY,
	chat_id        TEXT NOT NULL,
	user_id        TEXT NOT NULL,
	agent          TEXT NOT NULL,
	thread_id      TEXT NOT NULL,
	context_hash   TEXT NOT NULL DEFAULT '',
	turn_count     INTEGER NOT NULL DEFAULT 0,
	reported_input INTEGER NOT NULL DEFAULT 0,
	reported_output INTEGER NOT NULL DEFAULT 0,
	last_active_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_chat_user ON sessions(chat_id, user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_last_active ON sessions(last_active_at);

CREATE TABLE IF NOT EXISTS audit_logs (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	bot_name      TEXT NOT NULL DEFAULT '',
	chat_id       TEXT NOT NULL,
	user_id       TEXT NOT NULL,
	msgid         TEXT NOT NULL UNIQUE,
	agent         TEXT NOT NULL DEFAULT '',
	model         TEXT NOT NULL DEFAULT '',
	prompt        TEXT NOT NULL DEFAULT '',
	reply_preview TEXT NOT NULL DEFAULT '',
	status        TEXT NOT NULL,
	error_msg     TEXT NOT NULL DEFAULT '',
	duration_ms   INTEGER NOT NULL DEFAULT 0,
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	details TEXT NOT NULL DEFAULT '{}',
	created_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_audit_chat ON audit_logs(chat_id, created_at);

CREATE TABLE IF NOT EXISTS message_dedup (
	msgid      TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_dedup_created ON message_dedup(created_at);

CREATE TABLE IF NOT EXISTS recent_replies (
	stream_id  TEXT PRIMARY KEY,
	chat_id    TEXT NOT NULL,
	user_id    TEXT NOT NULL,
	agent      TEXT NOT NULL DEFAULT '',
	model      TEXT NOT NULL DEFAULT '',
	role       TEXT NOT NULL DEFAULT '',
	question   TEXT NOT NULL DEFAULT '',
	answer     TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_replies_chat ON recent_replies(chat_id, created_at DESC);

CREATE TABLE IF NOT EXISTS feedback_logs (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	event_key  TEXT NOT NULL UNIQUE,
	stream_id  TEXT NOT NULL,
	chat_id    TEXT NOT NULL,
	voter      TEXT NOT NULL,
	rating     INTEGER NOT NULL,
	reasons    TEXT NOT NULL DEFAULT '[]',
	comment    TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_feedback_stream ON feedback_logs(stream_id, created_at);
CREATE INDEX IF NOT EXISTS idx_feedback_voter ON feedback_logs(stream_id,voter,created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS idx_feedback_created ON feedback_logs(created_at);

CREATE TABLE IF NOT EXISTS kv_state (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
`

func isEphemeralSQLitePath(dbPath string) bool {
	trimmed := strings.TrimSpace(dbPath)
	return trimmed == "" ||
		trimmed == ":memory:" ||
		strings.HasPrefix(trimmed, "file::memory:") ||
		strings.Contains(trimmed, "mode=memory")
}

func sqliteDSN(dbPath string) string {
	const pragmas = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	if dbPath == ":memory:" {
		return "file::memory:?" + pragmas
	}
	if strings.HasPrefix(strings.TrimSpace(dbPath), "file:") {
		sep := "?"
		if strings.Contains(dbPath, "?") {
			sep = "&"
		}
		return strings.TrimSpace(dbPath) + sep + pragmas
	}
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	slashed := filepath.ToSlash(dbPath)
	// Escape SQLite URI reserved characters in path components.
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(slashed)
	if !strings.HasPrefix(escaped, "/") {
		escaped = "/" + escaped
	}
	return "file://" + escaped + "?" + pragmas
}

func sqliteReadOnlyDSN(dbPath string) string {
	return sqliteDSN(dbPath) + "&_pragma=query_only(1)"
}

func Open(dbPath string) (*Store, error) {
	ephemeral := isEphemeralSQLitePath(dbPath)
	if !ephemeral {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single writer pool avoids SQLITE_BUSY under concurrent goroutines.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	var journalMode string
	if _, err := db.Exec("PRAGMA busy_timeout=5000;"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite pragma %q: %w", "PRAGMA busy_timeout=5000;", err)
	}
	if err := db.QueryRow("PRAGMA journal_mode=WAL;").Scan(&journalMode); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite pragma %q: %w", "PRAGMA journal_mode=WAL;", err)
	}
	for _, p := range []string{
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
	} {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite pragma %q: %w", p, err)
		}
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	for _, col := range []string{"default_env", "effort"} {
		if err := ensureColumn(db, "group_options", col, "TEXT NOT NULL DEFAULT ''"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate group_options.%s: %w", col, err)
		}
	}
	for _, col := range []string{"reported_input", "reported_output"} {
		if err := ensureColumn(db, "sessions", col, "INTEGER NOT NULL DEFAULT 0"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate sessions.%s: %w", col, err)
		}
	}
	if err := ensureColumn(db, "turn_recovery", "scope_hash", "TEXT NOT NULL DEFAULT ''"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate turn_recovery.scope_hash: %w", err)
	}
	if err := ensureColumn(db, "audit_logs", "details", "TEXT NOT NULL DEFAULT '{}'"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate audit_logs.details: %w", err)
	}

	var readDB *sql.DB
	if !ephemeral && strings.EqualFold(journalMode, "wal") {
		readDB, err = sql.Open("sqlite", sqliteReadOnlyDSN(dbPath))
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("open sqlite reader: %w", err)
		}
		readDB.SetMaxOpenConns(4)
		readDB.SetMaxIdleConns(4)
		if err := readDB.Ping(); err != nil {
			_ = readDB.Close()
			_ = db.Close()
			return nil, fmt.Errorf("ping sqlite reader: %w", err)
		}
	}
	return &Store{db: db, readDB: readDB}, nil
}

func ensureColumn(db *sql.DB, table, column, def string) error {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if strings.EqualFold(name, column) {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, def))
	return err
}

func (s *Store) reader() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var readErr, writeErr error
	if s.readDB != nil && s.readDB != s.db {
		readErr = s.readDB.Close()
	}
	if s.db != nil {
		writeErr = s.db.Close()
	}
	return errors.Join(readErr, writeErr)
}

// --- Dedup ---

// MarkMessageSeen atomically inserts msgid and returns true if this is the first time seeing it.
// BeginMessage atomically claims a callback and writes a minimal receipt.
// Never acknowledge the dedup key alone if the audit table is unavailable.
func (s *Store) BeginMessage(a *AuditLog) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if a.CreatedAt == 0 {
		a.CreatedAt = time.Now().Unix()
	}
	result, err := tx.Exec(`INSERT OR IGNORE INTO message_dedup(msgid,created_at) VALUES(?,?)`, a.MsgID, a.CreatedAt)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	// A delayed retry can arrive after the short dedup cache was pruned.
	result, err = tx.Exec(`INSERT INTO audit_logs(bot_name,chat_id,user_id,msgid,status,created_at)
		VALUES(?,?,?,?,'received',?) ON CONFLICT(msgid) DO NOTHING`, a.BotName, a.ChatID, a.UserID, a.MsgID, a.CreatedAt)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

func (s *Store) MarkMessageSeen(msgID string, now time.Time) (bool, error) {
	if strings.TrimSpace(msgID) == "" {
		return true, nil
	}
	res, err := s.db.Exec(
		`INSERT OR IGNORE INTO message_dedup(msgid, created_at) VALUES (?, ?)`,
		msgID, now.Unix(),
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) PruneDedup(olderThan time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM message_dedup WHERE created_at < ?`, olderThan.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- Groups ---

func (s *Store) GetGroup(chatID string) (*Group, error) {
	row := s.reader().QueryRow(`
		SELECT chat_id, name, enabled, agent, model, role, repo_alias, repo_origin_path,
		       branch, worktree_path, related_dirs, allowed_users, blocked_users,
		       context_hash, epoch, last_sync_at, created_at, updated_at,
               COALESCE((SELECT allowlist FROM group_options WHERE chat_id=groups.chat_id),0),
               COALESCE((SELECT projects FROM group_options WHERE chat_id=groups.chat_id),'[]'),
               COALESCE((SELECT default_env FROM group_options WHERE chat_id=groups.chat_id),''),
               COALESCE((SELECT effort FROM group_options WHERE chat_id=groups.chat_id),'')
        FROM groups WHERE chat_id = ?`, chatID)
	g, err := scanGroup(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return g, err
}

func (s *Store) ListGroups() ([]*Group, error) {
	rows, err := s.reader().Query(`
		SELECT chat_id, name, enabled, agent, model, role, repo_alias, repo_origin_path,
		       branch, worktree_path, related_dirs, allowed_users, blocked_users,
		       context_hash, epoch, last_sync_at, created_at, updated_at,
               COALESCE((SELECT allowlist FROM group_options WHERE chat_id=groups.chat_id),0),
               COALESCE((SELECT projects FROM group_options WHERE chat_id=groups.chat_id),'[]'),
               COALESCE((SELECT default_env FROM group_options WHERE chat_id=groups.chat_id),''),
               COALESCE((SELECT effort FROM group_options WHERE chat_id=groups.chat_id),'')
        FROM groups ORDER BY updated_at DESC, chat_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Group
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) UpsertGroup(g *Group) error { return s.SaveGroup(g, false) }

// Archive answers from the previous workspace atomically with the new
// settings. Personal threads keep their last seen context until the next turn.
func (s *Store) SaveGroup(g *Group, archiveAnswers bool) error {
	return s.SaveGroupWithRevision(g, archiveAnswers, nil)
}

// A revision deliberately excludes the access list, privileges, threads and
// worktree directories. Rebinding must go through current repository checks.
type ContextRevision struct {
	At        int64
	Text, Env string
	Projects  []Project
}

func (s *Store) ContextHistory(chat string) ([]ContextRevision, error) {
	raw, err := s.GetKV("context-history:" + chat)
	if err != nil || raw == "" {
		return nil, err
	}
	var versions []ContextRevision
	err = json.Unmarshal([]byte(raw), &versions)
	return versions, err
}

func (s *Store) SaveGroupWithRevision(g *Group, archiveAnswers bool, prior *ContextRevision) error {
	now := time.Now().Unix()
	if g.CreatedAt == 0 {
		g.CreatedAt = now
	}
	g.UpdatedAt = now
	if g.Epoch <= 0 {
		g.Epoch = 1
	}
	if g.Role == "" {
		g.Role = "dev"
	}
	relatedJSON, _ := json.Marshal(nonNilSlice(g.RelatedDirs))
	allowedJSON, _ := json.Marshal(nonNilSlice(g.AllowedUsers))
	blockedJSON, _ := json.Marshal(nonNilSlice(g.BlockedUsers))

	enabledInt := 0
	if g.Enabled {
		enabledInt = 1
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
		INSERT INTO groups (
			chat_id, name, enabled, agent, model, role, repo_alias, repo_origin_path,
			branch, worktree_path, related_dirs, allowed_users, blocked_users,
			context_hash, epoch, last_sync_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id) DO UPDATE SET
			name=excluded.name,
			enabled=excluded.enabled,
			agent=excluded.agent,
			model=excluded.model,
			role=excluded.role,
			repo_alias=excluded.repo_alias,
			repo_origin_path=excluded.repo_origin_path,
			branch=excluded.branch,
			worktree_path=excluded.worktree_path,
			related_dirs=excluded.related_dirs,
			allowed_users=excluded.allowed_users,
			blocked_users=excluded.blocked_users,
			context_hash=excluded.context_hash,
			epoch=excluded.epoch,
			last_sync_at=excluded.last_sync_at,
			updated_at=excluded.updated_at`,
		g.ChatID, g.Name, enabledInt, g.Agent, g.Model, g.Role, g.RepoAlias, g.RepoOriginPath,
		g.Branch, g.WorktreePath, string(relatedJSON), string(allowedJSON), string(blockedJSON),
		g.ContextHash, g.Epoch, g.LastSyncAt, g.CreatedAt, g.UpdatedAt,
	)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(g.Projects)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO group_options(chat_id,allowlist,projects,default_env,effort) VALUES(?,?,?,?,?)", g.ChatID, g.Allowlist || len(g.AllowedUsers) > 0, string(raw), strings.TrimSpace(g.DefaultEnv), g.Effort); err != nil {
		return err
	}
	if prior != nil {
		key := "context-history:" + g.ChatID
		var previous string
		var history []ContextRevision
		err = tx.QueryRow("SELECT value FROM kv_state WHERE key=?", key).Scan(&previous)
		if err == nil {
			if err = json.Unmarshal([]byte(previous), &history); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		history = append([]ContextRevision{*prior}, history[:min(4, len(history))]...)
		data, err := json.Marshal(history)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT OR REPLACE INTO kv_state(key,value,updated_at) VALUES(?,?,?)", key, string(data), now); err != nil {
			return err
		}
	}
	if archiveAnswers {
		for _, q := range []string{"DELETE FROM turn_recovery WHERE chat_id=?", "INSERT OR IGNORE INTO archived_reply_ids SELECT stream_id FROM recent_replies WHERE chat_id=?"} {
			if _, err = tx.Exec(q, g.ChatID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) UpdateGroupLastSync(chatID string, syncedAt int64) error {
	_, err := s.db.Exec(
		`UPDATE groups SET last_sync_at = ?, updated_at = ? WHERE chat_id = ?`,
		syncedAt, time.Now().Unix(), chatID,
	)
	return err
}

type scannable interface {
	Scan(dest ...any) error
}

func scanGroup(row scannable) (*Group, error) {
	var g Group
	var enabledInt int
	var relatedJSON, allowedJSON, blockedJSON, projects string
	err := row.Scan(
		&g.ChatID, &g.Name, &enabledInt, &g.Agent, &g.Model, &g.Role, &g.RepoAlias, &g.RepoOriginPath,
		&g.Branch, &g.WorktreePath, &relatedJSON, &allowedJSON, &blockedJSON,
		&g.ContextHash, &g.Epoch, &g.LastSyncAt, &g.CreatedAt, &g.UpdatedAt, &g.Allowlist, &projects, &g.DefaultEnv, &g.Effort,
	)
	if err != nil {
		return nil, err
	}
	g.Enabled = enabledInt != 0
	_ = json.Unmarshal([]byte(relatedJSON), &g.RelatedDirs)
	if json.Unmarshal([]byte(allowedJSON), &g.AllowedUsers) != nil || json.Unmarshal([]byte(blockedJSON), &g.BlockedUsers) != nil || json.Unmarshal([]byte(projects), &g.Projects) != nil {
		return nil, errors.New("群授权或项目数据无效")
	}
	g.Allowlist = g.Allowlist || len(g.AllowedUsers) > 0
	return &g, nil
}

// --- Sessions ---

func SessionKey(chatID, userID, agent string) string {
	return sessionkey.User(chatID, userID) + agent
}

func (s *Store) GetSession(chatID, userID, agent string) (*Session, error) {
	key := SessionKey(chatID, userID, agent)
	row := s.reader().QueryRow(`
		SELECT session_key, chat_id, user_id, agent, thread_id, context_hash, turn_count, last_active_at, reported_input, reported_output
		FROM sessions WHERE session_key = ? AND chat_id=? AND user_id=? AND agent=?`, key, chatID, userID, agent)
	var sess Session
	err := row.Scan(
		&sess.SessionKey, &sess.ChatID, &sess.UserID, &sess.Agent,
		&sess.ThreadID, &sess.ContextHash, &sess.TurnCount, &sess.LastActiveAt, &sess.ReportedInput, &sess.ReportedOutput,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sess, nil
}

func (s *Store) SaveSession(sess *Session) error {
	key := SessionKey(sess.ChatID, sess.UserID, sess.Agent)
	if sess.SessionKey != "" && sess.SessionKey != key {
		return errors.New("inconsistent session key")
	}
	sess.SessionKey = key
	if sess.LastActiveAt == 0 {
		sess.LastActiveAt = time.Now().Unix()
	}
	_, err := s.db.Exec(`
		INSERT INTO sessions (session_key, chat_id, user_id, agent, thread_id, context_hash, turn_count, last_active_at, reported_input, reported_output)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			thread_id=excluded.thread_id,
			context_hash=excluded.context_hash,
			turn_count=excluded.turn_count,
			reported_input=excluded.reported_input,
			reported_output=excluded.reported_output,
			last_active_at=excluded.last_active_at`,
		sess.SessionKey, sess.ChatID, sess.UserID, sess.Agent,
		sess.ThreadID, sess.ContextHash, sess.TurnCount, sess.LastActiveAt, sess.ReportedInput, sess.ReportedOutput,
	)
	return err
}

// Recovery is private to the initiating user and authority. Never use it as group context.
type Recovery struct {
	Answer, Scope string
	Pending       bool
	Reply         *RecoveryReply
}

// RecoveryReply contains only the filtered metadata needed when a group's
// first confirmed delivery happens on /last rather than the original turn.
type RecoveryReply struct {
	StreamID, Question, Model, Role string
}

// As with Session.ContextHash, append optional metadata after a newline.
// Legacy rows remain readable. Old binaries fail the exact scope check on
// newer rows rather than displaying an encoded payload as an answer.
func (r Recovery) storedScope() string {
	if r.Reply == nil {
		return r.Scope
	}
	raw, _ := json.Marshal(r.Reply)
	return r.Scope + "\n" + string(raw)
}

func (s *Store) SaveRecovery(chat, user, engine string, r Recovery) error {
	if r.Scope == "" || strings.Contains(r.Scope, "\n") || (r.Reply != nil && r.Reply.StreamID == "") {
		return errors.New("invalid recovery scope or metadata")
	}
	_, err := s.db.Exec("INSERT OR REPLACE INTO turn_recovery(session_key,chat_id,user_id,answer,pending,scope_hash,updated_at) VALUES(?,?,?,?,?,?,?)", SessionKey(chat, user, engine), chat, user, r.Answer, r.Pending, r.storedScope(), time.Now().Unix())
	return err
}

func (s *Store) ConfirmRecovery(chat, user, engine string) error {
	_, err := s.db.Exec("UPDATE turn_recovery SET pending=0 WHERE session_key=? AND chat_id=? AND user_id=?", SessionKey(chat, user, engine), chat, user)
	return err
}
func (s *Store) Recovery(chat, user, engine string) (Recovery, error) {
	var r Recovery
	err := s.reader().QueryRow("SELECT answer,pending,scope_hash FROM turn_recovery WHERE session_key=? AND chat_id=? AND user_id=? AND updated_at>=?", SessionKey(chat, user, engine), chat, user, time.Now().Add(-30*time.Minute).Unix()).Scan(&r.Answer, &r.Pending, &r.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return Recovery{}, nil
	}
	if scope, metadata, ok := strings.Cut(r.Scope, "\n"); ok {
		if json.Unmarshal([]byte(metadata), &r.Reply) != nil || r.Reply == nil || r.Reply.StreamID == "" {
			return Recovery{}, errors.New("invalid recovery metadata")
		}
		r.Scope = scope
	}
	return r, err
}

// ForgetThread invalidates only the failed resume. Unlike a user reset, an
// expired CLI thread must not discard a recoverable answer or a newer thread.
func (s *Store) ForgetThread(chatID, userID, agent, threadID string) error {
	_, err := s.db.Exec("DELETE FROM sessions WHERE session_key=? AND chat_id=? AND user_id=? AND agent=? AND thread_id=?",
		SessionKey(chatID, userID, agent), chatID, userID, agent, threadID)
	return err
}

func (s *Store) DeleteSession(chatID, userID, agent string) (int64, error) {
	key := SessionKey(chatID, userID, agent)
	return s.deleteSessions("session_key=? AND chat_id=? AND user_id=?", key, chatID, userID)
}

func (s *Store) DeleteUserSessions(chatID, userID string) (int64, error) {
	return s.deleteSessions("chat_id=? AND user_id=?", chatID, userID)
}
func (s *Store) DeleteChatSessions(chatID string) (int64, error) {
	return s.deleteSessions("chat_id=?", chatID)
}
func (s *Store) deleteSessions(where string, args ...any) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM turn_recovery WHERE "+where, args...); err != nil {
		return 0, err
	}
	res, err := tx.Exec("DELETE FROM sessions WHERE "+where, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

func (s *Store) PruneColdSessions(olderThan time.Time) (int64, error) {
	if _, err := s.db.Exec("DELETE FROM turn_recovery WHERE updated_at<?", time.Now().Add(-30*time.Minute).Unix()); err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`DELETE FROM sessions WHERE last_active_at < ?`, olderThan.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- Audit Logs ---

func (s *Store) InsertAudit(log *AuditLog) error {
	if log.CreatedAt == 0 {
		log.CreatedAt = time.Now().Unix()
	}
	details, err := json.Marshal(log.Details)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`
		INSERT INTO audit_logs (
			bot_name, chat_id, user_id, msgid, agent, model, prompt,
			reply_preview, status, error_msg, duration_ms, input_tokens, output_tokens, created_at,details
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,?)
		ON CONFLICT(msgid) DO UPDATE SET
			agent=excluded.agent,
 model=excluded.model,
 prompt=excluded.prompt,
 reply_preview=excluded.reply_preview,
			status=excluded.status,
			error_msg=excluded.error_msg,
			duration_ms=excluded.duration_ms,
			input_tokens=excluded.input_tokens,
			output_tokens=excluded.output_tokens, details=excluded.details`,
		log.BotName, log.ChatID, log.UserID, log.MsgID, log.Agent, log.Model, log.Prompt,
		log.ReplyPreview, log.Status, log.ErrorMsg, log.DurationMS, log.InputTokens, log.OutputTokens, log.CreatedAt, string(details),
	)
	return err
}

// RecoverAbortedRuns marks unfinished receipts and tasks left over from a previous
// crash or forced shutdown as "aborted" so statistics stay accurate.
func (s *Store) RecoverAbortedRuns() (int64, error) {
	res, err := s.db.Exec(`
		UPDATE audit_logs
		SET status = 'aborted', error_msg = CASE WHEN error_msg = '' THEN 'process restarted mid-turn' ELSE error_msg END
		WHERE status IN ('running','received')`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) PruneOldAudits(olderThan time.Time) (int64, error) {
	cutoff := olderThan.Unix()
	res, err := s.db.Exec(`DELETE FROM audit_logs WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	_, _ = s.db.Exec(`DELETE FROM feedback_logs WHERE created_at < ?`, cutoff)
	return res.RowsAffected()
}

// --- Recent Replies & Feedback ---

const saveReplySQL = `
	INSERT OR REPLACE INTO recent_replies (
		stream_id, chat_id, user_id, agent, model, role, question, answer, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

func (s *Store) SaveRecentReply(r *RecentReply) error {
	if r.CreatedAt == 0 {
		r.CreatedAt = time.Now().Unix()
	}
	_, err := s.db.Exec(saveReplySQL,
		r.StreamID, r.ChatID, r.UserID, r.Agent, r.Model, r.Role, r.Question, r.Answer, r.CreatedAt,
	)
	return err
}

func (s *Store) LatestReplyInChat(chatID string) (*RecentReply, error) {
	row := s.reader().QueryRow(`
		SELECT stream_id, chat_id, user_id, agent, model, role, question, answer, created_at
		FROM recent_replies WHERE chat_id = ? AND agent NOT LIKE '%:exec'
			AND stream_id NOT IN (SELECT stream_id FROM archived_reply_ids)
		ORDER BY created_at DESC,rowid DESC LIMIT 1`, chatID)
	var r RecentReply
	err := row.Scan(&r.StreamID, &r.ChatID, &r.UserID, &r.Agent, &r.Model, &r.Role, &r.Question, &r.Answer, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListRecentRepliesInChat returns the newest delivered public replies within the
// same chat since cutoff, used for cross-user quote and business-ID follow-up matching.
func (s *Store) ListRecentRepliesInChat(chatID string, since time.Time, limit int) ([]*RecentReply, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.reader().Query(`
		SELECT stream_id, chat_id, user_id, agent, model, role, question, answer, created_at
		FROM recent_replies
		WHERE chat_id = ? AND created_at >= ? AND agent NOT LIKE '%:exec'
			AND stream_id NOT IN (SELECT stream_id FROM archived_reply_ids)
			AND NOT EXISTS (
				SELECT 1 FROM feedback_logs f WHERE f.stream_id=recent_replies.stream_id
				AND f.chat_id=recent_replies.chat_id AND f.rating=2 AND `+latestVote+`
			)
		ORDER BY created_at DESC,rowid DESC
		LIMIT ?`, chatID, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RecentReply
	for rows.Next() {
		var r RecentReply
		if err := rows.Scan(&r.StreamID, &r.ChatID, &r.UserID, &r.Agent, &r.Model, &r.Role, &r.Question, &r.Answer, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

func (s *Store) GetReplyByStreamID(streamID string) (*RecentReply, error) {
	row := s.reader().QueryRow(`
		SELECT stream_id, chat_id, user_id, agent, model, role, question, answer, created_at
		FROM recent_replies
		WHERE stream_id = COALESCE((SELECT value FROM kv_state WHERE key='replay:' || ?), ?)
		AND agent NOT LIKE '%:exec'`, streamID, streamID)
	var r RecentReply
	err := row.Scan(&r.StreamID, &r.ChatID, &r.UserID, &r.Agent, &r.Model, &r.Role, &r.Question, &r.Answer, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) RecordFeedback(f *FeedbackLog) (bool, error) {
	if f.CreatedAt == 0 {
		f.CreatedAt = time.Now().Unix()
	}
	reasonsJSON, _ := json.Marshal(nonNilIntSlice(f.Reasons))
	res, err := s.db.Exec(`
		INSERT OR IGNORE INTO feedback_logs (
			event_key, stream_id, chat_id, voter, rating, reasons, comment, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		f.EventKey, f.StreamID, f.ChatID, f.Voter, f.Rating, string(reasonsJSON), f.Comment, f.CreatedAt,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) PruneOldReplies(olderThan time.Time) (int64, error) {
	if _, err := s.db.Exec("DELETE FROM kv_state WHERE key GLOB 'replay:*' AND updated_at < ?", olderThan.Unix()); err != nil {
		return 0, err
	}
	if _, err := s.db.Exec("DELETE FROM archived_reply_ids WHERE stream_id IN (SELECT stream_id FROM recent_replies WHERE created_at < ?)", olderThan.Unix()); err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`DELETE FROM recent_replies WHERE created_at < ?`, olderThan.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- Stats ---

func (s *Store) QueryStats(since time.Time) (*StatsSummary, error) {
	rd := s.reader()
	sinceUnix := since.Unix()
	st := &StatsSummary{}
	row := rd.QueryRow(`
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status IN ('error','timeout','partial','delivery_unknown') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'timeout' THEN 1 ELSE 0 END), 0),
			COALESCE(CAST(AVG(CASE WHEN duration_ms > 0 THEN duration_ms END) AS INTEGER), 0),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COUNT(DISTINCT chat_id),
			COUNT(DISTINCT user_id)
		FROM audit_logs
		WHERE created_at >= ? AND status NOT IN ('command','received','declined')`, sinceUnix)
	if err := row.Scan(
		&st.TotalRequests, &st.SuccessCount, &st.ErrorCount, &st.TimeoutCount, &st.AvgDurationMS,
		&st.InputTokens, &st.OutputTokens, &st.ActiveGroups, &st.ActiveUsers,
	); err != nil {
		return nil, err
	}

	// Collect per-agent breakdown and exact P50/P95 durations.
	rows, err := rd.Query(`
		SELECT agent, status, duration_ms, input_tokens, output_tokens
		FROM audit_logs
		WHERE created_at >= ? AND status NOT IN ('command','received','declined')`, sinceUnix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var allDurs []int64
	type agg struct {
		stat AgentStats
		durs []int64
		sum  int64
	}
	byAgent := map[string]*agg{}
	for rows.Next() {
		var agName, status string
		var dur, inTok, outTok int64
		if err := rows.Scan(&agName, &status, &dur, &inTok, &outTok); err != nil {
			return nil, err
		}
		if dur > 0 {
			allDurs = append(allDurs, dur)
		}
		key := strings.TrimSpace(agName)
		if key == "" {
			key = "unknown"
		}
		a := byAgent[key]
		if a == nil {
			a = &agg{stat: AgentStats{Agent: key}}
			byAgent[key] = a
		}
		a.stat.TotalRequests++
		switch status {
		case "ok":
			a.stat.SuccessCount++
		case "timeout":
			a.stat.ErrorCount++
			a.stat.TimeoutCount++
		case "error", "partial", "delivery_unknown":
			a.stat.ErrorCount++
		}
		if dur > 0 {
			a.durs = append(a.durs, dur)
			a.sum += dur
		}
		a.stat.InputTokens += inTok
		a.stat.OutputTokens += outTok
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	st.P50DurationMS = percentileInt64(allDurs, 50)
	st.P95DurationMS = percentileInt64(allDurs, 95)

	st.ByAgent = make([]AgentStats, 0, len(byAgent))
	for _, a := range byAgent {
		if len(a.durs) > 0 {
			a.stat.AvgDurationMS = a.sum / int64(len(a.durs))
			a.stat.P50DurationMS = percentileInt64(a.durs, 50)
			a.stat.P95DurationMS = percentileInt64(a.durs, 95)
		}
		st.ByAgent = append(st.ByAgent, a.stat)
	}
	slices.SortFunc(st.ByAgent, func(x, y AgentStats) int {
		if x.TotalRequests != y.TotalRequests {
			if x.TotalRequests > y.TotalRequests {
				return -1
			}
			return 1
		}
		return strings.Compare(x.Agent, y.Agent)
	})

	// Latest feedback vote per (stream_id, voter)
	fbRow := rd.QueryRow(`
		WITH latest AS (
			SELECT f.rating
			FROM feedback_logs f
			WHERE f.created_at >= ?
			  AND `+latestVote+`
		)
		SELECT
			COALESCE(SUM(CASE WHEN rating = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN rating = 2 THEN 1 ELSE 0 END), 0)
		FROM latest`, sinceUnix)
	if err := fbRow.Scan(&st.Likes, &st.Dislikes); err != nil {
		return nil, err
	}

	draftRow := rd.QueryRow(`
		SELECT
			COUNT(*),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0)
		FROM audit_logs
		WHERE created_at >= ? AND status = 'command' AND (input_tokens > 0 OR output_tokens > 0)`, sinceUnix)
	if err := draftRow.Scan(&st.DraftCalls, &st.DraftInputTokens, &st.DraftOutputTokens); err != nil {
		return nil, err
	}
	return st, nil
}

func percentileInt64(values []int64, pct int) int64 {
	n := len(values)
	if n == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	idx := (pct*n + 99) / 100
	if idx < 1 {
		idx = 1
	}
	if idx > n {
		idx = n
	}
	return sorted[idx-1]
}

// --- KV State (e.g. dynamic admins) ---

// ReadEnabledGroupCount excludes private conversations (see ReplyContext.conversationID).
// Opening the management screen must never create or migrate a database.
func ReadEnabledGroupCount(dbPath string) (int, error) {
	db, err := sql.Open("sqlite", sqliteDSN(dbPath)+"&mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var n int
	err = db.QueryRow("SELECT COUNT(*) FROM groups WHERE enabled=1 AND substr(chat_id,1,4) <> '~dm~'").Scan(&n)
	return n, err
}

// ReadKV opens an existing database without running setup or migrations.
// In particular, a running instance may have uncheckpointed WAL entries.
func ReadKV(dbPath, key string) (string, error) {
	db, err := sql.Open("sqlite", sqliteDSN(dbPath)+"&mode=ro")
	if err != nil {
		return "", err
	}
	defer db.Close()
	return (&Store{db: db}).GetKV(key)
}

func (s *Store) GetKV(key string) (string, error) {
	var val string
	err := s.reader().QueryRow(`SELECT value FROM kv_state WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return val, err
}

func (s *Store) SetKV(key, value string) error {
	_, err := s.db.Exec(`
		INSERT INTO kv_state(key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, value, time.Now().Unix(),
	)
	return err
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func nonNilIntSlice(in []int) []int {
	if in == nil {
		return []int{}
	}
	return in
}
