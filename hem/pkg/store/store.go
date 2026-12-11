package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// TransportType indicates how to reach a moneypenny.
const (
	TransportFIFO = "fifo"
	TransportMI6  = "mi6"
)

// Moneypenny represents a registered moneypenny instance.
type Moneypenny struct {
	Name                 string
	TransportType        string // "fifo" or "mi6"
	FIFOIn               string // path to input FIFO (for fifo transport)
	FIFOOut              string // path to output FIFO (for fifo transport)
	MI6Addr              string // mi6 address host/session_id (for mi6 transport)
	MI6ServerFingerprint string // required SHA256 fingerprint of the MI6 server
	IsDefault            bool
	Enabled              bool // false = disabled, hidden from dashboard/sessions
	CreatedAt            time.Time
}

// Session represents a tracked session (mapping session to moneypenny).
type Session struct {
	SessionID       string
	MoneypennyName  string
	ProjectID       string
	ParentSessionID string // non-empty for sub-sessions
	HemStatus       string // "active" or "completed"
	Reviewed        bool   // true if user has seen latest response
	CallbackPrompt  string // prompt to queue to parent when this sub-session completes
	Nick            string // optional short nickname/alias for the session
	CreatedAt       time.Time
}

// Project represents a project that groups sessions.
type Project struct {
	ID                  string
	Name                string
	Status              string // active, paused, done
	Category            string
	Moneypenny          string
	Paths               string // JSON array
	DefaultAgent        string
	DefaultSystemPrompt string
	CreatedAt           time.Time
	UpdatedAt           time.Time
	ActiveSessions      int
	CompletedSessions   int
}

// Trait is a reusable, hem-level system-prompt snippet that can be toggled
// on/off per session. Selected traits are composed into the agent's system
// prompt at session create/update time.
type Trait struct {
	ID               string
	Name             string
	Prompt           string
	EnabledByDefault bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Store manages Hem's SQLite database.
type Store struct {
	db *sql.DB
}

// New opens (or creates) the SQLite database at dbPath and initialises the schema.
func New(dbPath string) (*Store, error) {
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	// Enable WAL mode.
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("enable WAL: %w", err)
	}

	// Enable foreign keys.
	if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		db.Close()
		return nil, fmt.Errorf("enable foreign keys: %w", err)
	}

	// Create tables.
	schema := `
CREATE TABLE IF NOT EXISTS moneypennies (
    name TEXT PRIMARY KEY,
    transport_type TEXT NOT NULL,
    fifo_in TEXT NOT NULL DEFAULT '',
    fifo_out TEXT NOT NULL DEFAULT '',
    mi6_addr TEXT NOT NULL DEFAULT '',
    mi6_server_fingerprint TEXT NOT NULL DEFAULT '',
    is_default INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS projects (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    status TEXT NOT NULL DEFAULT 'active',
    category TEXT NOT NULL DEFAULT '',
    moneypenny TEXT NOT NULL DEFAULT '',
    paths TEXT NOT NULL DEFAULT '[]',
    default_agent TEXT NOT NULL DEFAULT 'claude',
    default_system_prompt TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS project_artifacts (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    metadata TEXT NOT NULL,
    content BLOB NOT NULL,
    PRIMARY KEY (project_id, id)
);

CREATE TABLE IF NOT EXISTS sessions (
    session_id TEXT PRIMARY KEY,
    moneypenny_name TEXT NOT NULL REFERENCES moneypennies(name) ON DELETE CASCADE,
    project_id TEXT NOT NULL DEFAULT '',
    hem_status TEXT NOT NULL DEFAULT 'active',
    reviewed INTEGER NOT NULL DEFAULT 0,
    callback_prompt TEXT NOT NULL DEFAULT '',
    nick TEXT NOT NULL DEFAULT '',
    visible_revision INTEGER NOT NULL DEFAULT 0,
    visible_generation INTEGER NOT NULL DEFAULT 0,
    observed_revision INTEGER,
    observed_generation INTEGER,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS processed_schedule_ready (
    session_id TEXT PRIMARY KEY,
    ready_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS avatars (
    id TEXT PRIMARY KEY,
    session_id TEXT REFERENCES sessions(session_id) ON DELETE CASCADE,
    photo TEXT NOT NULL,
    version TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS defaults (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS project_category_defaults (
    name TEXT PRIMARY KEY,
    display INTEGER NOT NULL DEFAULT 1,
    override_filter INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS model_cache (
    moneypenny  TEXT NOT NULL,
    agent       TEXT NOT NULL,
    models_json TEXT NOT NULL,
    cached_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (moneypenny, agent)
);

CREATE TABLE IF NOT EXISTS traits (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    prompt TEXT NOT NULL DEFAULT '',
    enabled_by_default INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS session_traits (
    session_id TEXT NOT NULL,
    trait_id TEXT NOT NULL,
    PRIMARY KEY (session_id, trait_id)
);

CREATE TABLE IF NOT EXISTS ponsonbies (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    definition TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS session_ponsonbies (
    session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
    attachments TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS invocation_reply_leases (
    invoked_session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    invoker_session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (invoked_session_id, invoker_session_id)
);
CREATE INDEX IF NOT EXISTS idx_invocation_reply_leases_invoker
    ON invocation_reply_leases(invoker_session_id);
`
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}

	s := &Store{db: db}

	// Run migrations for existing databases.
	if err := s.migrateSchema(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}

	return s, nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// AddMoneypenny inserts a new moneypenny. Returns an error if the name already exists.
func (s *Store) AddMoneypenny(mp *Moneypenny) error {
	_, err := s.db.Exec(
		`INSERT INTO moneypennies (name, transport_type, fifo_in, fifo_out, mi6_addr, mi6_server_fingerprint, is_default, enabled)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		mp.Name, mp.TransportType, mp.FIFOIn, mp.FIFOOut, mp.MI6Addr, mp.MI6ServerFingerprint, boolToInt(mp.IsDefault), boolToInt(mp.Enabled),
	)
	if err != nil {
		return fmt.Errorf("add moneypenny %q: %w", mp.Name, err)
	}
	return nil
}

// GetMoneypenny retrieves a moneypenny by name. Returns nil, nil if not found.
func (s *Store) GetMoneypenny(name string) (*Moneypenny, error) {
	row := s.db.QueryRow(
		`SELECT name, transport_type, fifo_in, fifo_out, mi6_addr, mi6_server_fingerprint, is_default, enabled, created_at
		 FROM moneypennies WHERE name = ?`, name,
	)
	mp, err := scanMoneypenny(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get moneypenny %q: %w", name, err)
	}
	return mp, nil
}

// ListMoneypennies returns all registered moneypennies ordered by name.
func (s *Store) ListMoneypennies() ([]*Moneypenny, error) {
	rows, err := s.db.Query(
		`SELECT name, transport_type, fifo_in, fifo_out, mi6_addr, mi6_server_fingerprint, is_default, enabled, created_at
		 FROM moneypennies ORDER BY name`,
	)
	if err != nil {
		return nil, fmt.Errorf("list moneypennies: %w", err)
	}
	defer rows.Close()

	var result []*Moneypenny
	for rows.Next() {
		var mp Moneypenny
		var isDefault, enabled int
		if err := rows.Scan(&mp.Name, &mp.TransportType, &mp.FIFOIn, &mp.FIFOOut, &mp.MI6Addr, &mp.MI6ServerFingerprint, &isDefault, &enabled, &mp.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan moneypenny: %w", err)
		}
		mp.IsDefault = isDefault != 0
		mp.Enabled = enabled != 0
		result = append(result, &mp)
	}
	return result, rows.Err()
}

// DeleteMoneypenny removes a moneypenny by name. Also drops the model cache
// rows for that moneypenny so a re-add with the same name doesn't surface
// stale model lists.
func (s *Store) DeleteMoneypenny(name string) error {
	if _, err := s.db.Exec(`DELETE FROM model_cache WHERE moneypenny = ?`, name); err != nil {
		return fmt.Errorf("delete model_cache for %q: %w", name, err)
	}
	_, err := s.db.Exec(`DELETE FROM moneypennies WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("delete moneypenny %q: %w", name, err)
	}
	return nil
}

// RenameMoneypenny changes a registration name without losing its sessions or
// associated defaults, projects, and cached models.
func (s *Store) RenameMoneypenny(oldName, newName string) error {
	if strings.TrimSpace(newName) == "" || strings.TrimSpace(oldName) == "" {
		return fmt.Errorf("moneypenny names cannot be empty")
	}
	if oldName == newName {
		return fmt.Errorf("new moneypenny name must differ from %q", oldName)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin moneypenny rename: %w", err)
	}
	defer tx.Rollback()
	// Existing databases have an ON DELETE CASCADE foreign key without ON
	// UPDATE CASCADE. Defer its check until both the parent and children move.
	if _, err := tx.Exec(`PRAGMA defer_foreign_keys = ON`); err != nil {
		return fmt.Errorf("defer session foreign keys: %w", err)
	}
	result, err := tx.Exec(`UPDATE moneypennies SET name = ? WHERE name = ?`, newName, oldName)
	if err != nil {
		return fmt.Errorf("rename moneypenny %q to %q: %w", oldName, newName, err)
	}
	if count, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("check moneypenny rename: %w", err)
	} else if count == 0 {
		return fmt.Errorf("moneypenny %q not found", oldName)
	}
	for _, query := range []string{
		`UPDATE sessions SET moneypenny_name = ? WHERE moneypenny_name = ?`,
		`UPDATE projects SET moneypenny = ? WHERE moneypenny = ?`,
		`UPDATE model_cache SET moneypenny = ? WHERE moneypenny = ?`,
		`UPDATE ponsonbies SET definition=json_set(definition,'$.moneypenny',?) WHERE json_extract(definition,'$.moneypenny')=?`,
		`UPDATE defaults SET value = ? WHERE key = 'moneypenny' AND value = ?`,
	} {
		if _, err := tx.Exec(query, newName, oldName); err != nil {
			return fmt.Errorf("update moneypenny references: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit moneypenny rename: %w", err)
	}
	return nil
}

// CachedModelEntry pairs a cached model identifier with its display name.
// Mirrors the moneypenny ModelInfo shape so the cache can round-trip without
// loss when populated from list_models responses.
type CachedModelEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// GetCachedModels returns the cached model list for a (moneypenny, agent)
// pair plus the time it was last refreshed. Returns nil, zero-time, nil if
// no row exists (callers treat that as a cache miss).
func (s *Store) GetCachedModels(moneypenny, agent string) ([]CachedModelEntry, time.Time, error) {
	var jsonStr string
	var cachedAt time.Time
	err := s.db.QueryRow(`SELECT models_json, cached_at FROM model_cache WHERE moneypenny = ? AND agent = ?`,
		moneypenny, agent).Scan(&jsonStr, &cachedAt)
	if err == sql.ErrNoRows {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("get cached models for %q/%q: %w", moneypenny, agent, err)
	}
	var entries []CachedModelEntry
	if err := json.Unmarshal([]byte(jsonStr), &entries); err != nil {
		// Treat a parse failure as a cache miss; the next refresh will heal it.
		return nil, time.Time{}, nil
	}
	return entries, cachedAt, nil
}

// SetCachedModels upserts the cached model list for a (moneypenny, agent)
// pair and stamps cached_at to now. Empty model lists are accepted but
// effectively useless; callers should only write meaningful results.
func (s *Store) SetCachedModels(moneypenny, agent string, models []CachedModelEntry) error {
	data, err := json.Marshal(models)
	if err != nil {
		return fmt.Errorf("marshal models: %w", err)
	}
	_, err = s.db.Exec(`
		INSERT INTO model_cache (moneypenny, agent, models_json, cached_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(moneypenny, agent) DO UPDATE SET
			models_json = excluded.models_json,
			cached_at   = excluded.cached_at`,
		moneypenny, agent, string(data))
	if err != nil {
		return fmt.Errorf("upsert cached models for %q/%q: %w", moneypenny, agent, err)
	}
	return nil
}

// SetDefaultMoneypenny clears the current default and sets the given name as default.
// Returns an error if the name does not exist.
func (s *Store) SetDefaultMoneypenny(name string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// Verify the moneypenny exists.
	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM moneypennies WHERE name = ?`, name).Scan(&exists); err != nil {
		return fmt.Errorf("check existence: %w", err)
	}
	if exists == 0 {
		return fmt.Errorf("moneypenny %q not found", name)
	}

	// Clear all defaults.
	if _, err := tx.Exec(`UPDATE moneypennies SET is_default = 0`); err != nil {
		return fmt.Errorf("clear defaults: %w", err)
	}

	// Set the new default.
	if _, err := tx.Exec(`UPDATE moneypennies SET is_default = 1 WHERE name = ?`, name); err != nil {
		return fmt.Errorf("set default: %w", err)
	}

	return tx.Commit()
}

// GetDefaultMoneypenny returns the current default moneypenny. Returns nil, nil if none is set.
func (s *Store) GetDefaultMoneypenny() (*Moneypenny, error) {
	row := s.db.QueryRow(
		`SELECT name, transport_type, fifo_in, fifo_out, mi6_addr, mi6_server_fingerprint, is_default, enabled, created_at
		 FROM moneypennies WHERE is_default = 1`,
	)
	mp, err := scanMoneypenny(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get default moneypenny: %w", err)
	}
	return mp, nil
}

// TrackSession records that a session is associated with a moneypenny.
// projectID may be empty.
func (s *Store) TrackSession(sessionID, moneypennyName string, projectID ...string) error {
	pid := ""
	if len(projectID) > 0 {
		pid = projectID[0]
	}
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO sessions (session_id, moneypenny_name, project_id, parent_session_id, hem_status, reviewed) VALUES (?, ?, ?, '', 'active', 0)`,
		sessionID, moneypennyName, pid,
	)
	if err != nil {
		return fmt.Errorf("track session %q: %w", sessionID, err)
	}
	return nil
}

// TrackSessionIfNew tracks a session only if it doesn't already exist in the store.
// Returns true if the session was newly inserted.
// Used by sync to adopt sessions from moneypennies without overwriting existing tracking data.
func (s *Store) TrackSessionIfNew(sessionID, moneypennyName string) (bool, error) {
	res, err := s.db.Exec(
		`INSERT OR IGNORE INTO sessions (session_id, moneypenny_name, project_id, parent_session_id, hem_status, reviewed) VALUES (?, ?, '', '', 'active', 0)`,
		sessionID, moneypennyName,
	)
	if err != nil {
		return false, fmt.Errorf("track session if new %q: %w", sessionID, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// GetSessionMoneypenny returns the moneypenny name for a session. Returns "" if not found.
func (s *Store) GetSessionMoneypenny(sessionID string) (string, error) {
	var name string
	err := s.db.QueryRow(
		`SELECT moneypenny_name FROM sessions WHERE session_id = ?`, sessionID,
	).Scan(&name)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get session moneypenny %q: %w", sessionID, err)
	}
	return name, nil
}

// ListTrackedSessions returns tracked sessions. If moneypennyFilter is non-empty,
// only sessions for that moneypenny are returned.
func (s *Store) ListTrackedSessions(moneypennyFilter string) ([]*Session, error) {
	var rows *sql.Rows
	var err error
	if moneypennyFilter == "" {
		rows, err = s.db.Query(
			`SELECT session_id, moneypenny_name, project_id, parent_session_id, hem_status, reviewed, callback_prompt, nick, created_at FROM sessions ORDER BY session_id`,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT session_id, moneypenny_name, project_id, parent_session_id, hem_status, reviewed, callback_prompt, nick, created_at FROM sessions WHERE moneypenny_name = ? ORDER BY session_id`,
			moneypennyFilter,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	var result []*Session
	for rows.Next() {
		var sess Session
		var reviewed int
		if err := rows.Scan(&sess.SessionID, &sess.MoneypennyName, &sess.ProjectID, &sess.ParentSessionID, &sess.HemStatus, &reviewed, &sess.CallbackPrompt, &sess.Nick, &sess.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		sess.Reviewed = reviewed != 0
		result = append(result, &sess)
	}
	return result, rows.Err()
}

// TrackSubSession records a sub-session with a parent link.
func (s *Store) TrackSubSession(sessionID, moneypennyName, parentSessionID string, projectID ...string) error {
	pid := ""
	if len(projectID) > 0 {
		pid = projectID[0]
	}
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO sessions (session_id, moneypenny_name, project_id, parent_session_id, hem_status, reviewed) VALUES (?, ?, ?, ?, 'active', 0)`,
		sessionID, moneypennyName, pid, parentSessionID,
	)
	if err != nil {
		return fmt.Errorf("track sub-session %q: %w", sessionID, err)
	}
	return nil
}

// SetSessionParent changes a session's parent relationship. An empty parent ID
// promotes the session to the top level.
func (s *Store) SetSessionParent(sessionID, parentSessionID string) error {
	res, err := s.db.Exec(`UPDATE sessions SET parent_session_id = ? WHERE session_id = ?`, parentSessionID, sessionID)
	if err != nil {
		return fmt.Errorf("set parent for session %q: %w", sessionID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("session %q not found", sessionID)
	}
	return nil
}

// SetSessionCallback stores a callback prompt for a session.
// When this sub-session completes, the callback is queued to the parent.
func (s *Store) SetSessionCallback(sessionID, callbackPrompt string) error {
	_, err := s.db.Exec(`UPDATE sessions SET callback_prompt = ? WHERE session_id = ?`, callbackPrompt, sessionID)
	if err != nil {
		return fmt.Errorf("set callback for %q: %w", sessionID, err)
	}
	return nil
}

// SetSessionNick sets (or clears, when nick is empty) the nickname for a session.
// Nicknames are unique case-insensitively across sessions; assigning a nick that
// another session already uses returns an error.
func (s *Store) SetSessionNick(sessionID, nick string) error {
	nick = strings.TrimSpace(nick)
	if nick != "" {
		var existing string
		err := s.db.QueryRow(
			`SELECT session_id FROM sessions WHERE nick <> '' AND LOWER(nick) = LOWER(?) AND session_id <> ?`,
			nick, sessionID,
		).Scan(&existing)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("check nick %q: %w", nick, err)
		}
		if err == nil && existing != "" {
			return fmt.Errorf("nick %q is already used by session %s", nick, existing)
		}
	}
	if _, err := s.db.Exec(`UPDATE sessions SET nick = ? WHERE session_id = ?`, nick, sessionID); err != nil {
		return fmt.Errorf("set nick for %q: %w", sessionID, err)
	}
	return nil
}

// GetSessionByNick returns the tracked session whose nick matches (case
// insensitively). Returns nil, nil when no session has that nick.
func (s *Store) GetSessionByNick(nick string) (*Session, error) {
	nick = strings.TrimSpace(nick)
	if nick == "" {
		return nil, nil
	}
	var sess Session
	var reviewed int
	err := s.db.QueryRow(
		`SELECT session_id, moneypenny_name, project_id, parent_session_id, hem_status, reviewed, callback_prompt, nick, created_at FROM sessions WHERE nick <> '' AND LOWER(nick) = LOWER(?)`,
		nick,
	).Scan(&sess.SessionID, &sess.MoneypennyName, &sess.ProjectID, &sess.ParentSessionID, &sess.HemStatus, &reviewed, &sess.CallbackPrompt, &sess.Nick, &sess.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get session by nick %q: %w", nick, err)
	}
	sess.Reviewed = reviewed != 0
	return &sess, nil
}

// ListSubSessions returns all sub-sessions for a given parent session.
func (s *Store) ListSubSessions(parentSessionID string) ([]*Session, error) {
	rows, err := s.db.Query(
		`SELECT session_id, moneypenny_name, project_id, parent_session_id, hem_status, reviewed, callback_prompt, nick, created_at FROM sessions WHERE parent_session_id = ? ORDER BY created_at`,
		parentSessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("list sub-sessions: %w", err)
	}
	defer rows.Close()

	var result []*Session
	for rows.Next() {
		var sess Session
		var reviewed int
		if err := rows.Scan(&sess.SessionID, &sess.MoneypennyName, &sess.ProjectID, &sess.ParentSessionID, &sess.HemStatus, &reviewed, &sess.CallbackPrompt, &sess.Nick, &sess.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan sub-session: %w", err)
		}
		sess.Reviewed = reviewed != 0
		result = append(result, &sess)
	}
	return result, rows.Err()
}

// GetSession returns a tracked session by ID. Returns nil, nil if not found.
func (s *Store) GetSession(sessionID string) (*Session, error) {
	var sess Session
	var reviewed int
	err := s.db.QueryRow(
		`SELECT session_id, moneypenny_name, project_id, parent_session_id, hem_status, reviewed, callback_prompt, nick, created_at FROM sessions WHERE session_id = ?`,
		sessionID,
	).Scan(&sess.SessionID, &sess.MoneypennyName, &sess.ProjectID, &sess.ParentSessionID, &sess.HemStatus, &reviewed, &sess.CallbackPrompt, &sess.Nick, &sess.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get session %q: %w", sessionID, err)
	}
	sess.Reviewed = reviewed != 0
	return &sess, nil
}

// DeleteTrackedSession removes a tracked session by ID, including all sub-sessions.
func (s *Store) DeleteTrackedSession(sessionID string) error {
	// Cascade: delete sub-sessions first.
	_, err := s.db.Exec(`DELETE FROM session_traits WHERE session_id IN (SELECT session_id FROM sessions WHERE parent_session_id = ?)`, sessionID)
	if err != nil {
		return fmt.Errorf("delete sub-session traits of %q: %w", sessionID, err)
	}
	_, err = s.db.Exec(`DELETE FROM sessions WHERE parent_session_id = ?`, sessionID)
	if err != nil {
		return fmt.Errorf("delete sub-sessions of %q: %w", sessionID, err)
	}
	_, err = s.db.Exec(`DELETE FROM sessions WHERE session_id = ?`, sessionID)
	if err != nil {
		return fmt.Errorf("delete session %q: %w", sessionID, err)
	}
	// Clear any trait selections for the deleted session so rows don't orphan.
	if _, err := s.db.Exec(`DELETE FROM session_traits WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("delete session_traits of %q: %w", sessionID, err)
	}
	return nil
}

// scanMoneypenny scans a single row into a Moneypenny.
func scanMoneypenny(row *sql.Row) (*Moneypenny, error) {
	var mp Moneypenny
	var isDefault, enabled int
	err := row.Scan(&mp.Name, &mp.TransportType, &mp.FIFOIn, &mp.FIFOOut, &mp.MI6Addr, &mp.MI6ServerFingerprint, &isDefault, &enabled, &mp.CreatedAt)
	if err != nil {
		return nil, err
	}
	mp.IsDefault = isDefault != 0
	mp.Enabled = enabled != 0
	return &mp, nil
}

// SetMoneypennyEnabled sets the enabled flag on a moneypenny.
func (s *Store) SetMoneypennyEnabled(name string, enabled bool) error {
	res, err := s.db.Exec(`UPDATE moneypennies SET enabled = ? WHERE name = ?`, boolToInt(enabled), name)
	if err != nil {
		return fmt.Errorf("set moneypenny enabled %q: %w", name, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("moneypenny %q not found", name)
	}
	return nil
}

// DisabledMoneypennyNames returns the set of disabled moneypenny names.
func (s *Store) DisabledMoneypennyNames() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT name FROM moneypennies WHERE enabled = 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		result[name] = true
	}
	return result, rows.Err()
}

// SetDefault sets a default value by key.
func (s *Store) SetDefault(key, value string) error {
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO defaults (key, value) VALUES (?, ?)`,
		key, value,
	)
	if err != nil {
		return fmt.Errorf("set default %q: %w", key, err)
	}
	return nil
}

// GetDefault returns a default value by key. Returns "" if not set.
func (s *Store) GetDefault(key string) (string, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM defaults WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get default %q: %w", key, err)
	}
	return value, nil
}

// DeleteDefault removes a default value by key.
func (s *Store) DeleteDefault(key string) error {
	_, err := s.db.Exec(`DELETE FROM defaults WHERE key = ?`, key)
	if err != nil {
		return fmt.Errorf("delete default %q: %w", key, err)
	}
	return nil
}

// ListDefaults returns all defaults as key-value pairs.
func (s *Store) ListDefaults() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM defaults ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("list defaults: %w", err)
	}
	defer rows.Close()

	result := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("scan default: %w", err)
		}
		result[k] = v
	}
	return result, rows.Err()
}

// ---------------------------------------------------------------------------
// Project methods
// ---------------------------------------------------------------------------

// CategoryDefault holds the shared session-list policy for a category.
type CategoryDefault struct {
	Display        bool
	OverrideFilter bool
}

// CategoryDefaults returns persisted category policies; absent categories display by default.
func (s *Store) CategoryDefaults() (map[string]CategoryDefault, error) {
	rows, err := s.db.Query(`SELECT name, display, override_filter FROM project_category_defaults`)
	if err != nil {
		return nil, fmt.Errorf("list category display defaults: %w", err)
	}
	defer rows.Close()
	result := make(map[string]CategoryDefault)
	for rows.Next() {
		var name string
		var setting CategoryDefault
		if err := rows.Scan(&name, &setting.Display, &setting.OverrideFilter); err != nil {
			return nil, fmt.Errorf("scan category display default: %w", err)
		}
		result[name] = setting
	}
	return result, rows.Err()
}

// SetCategoryDefault updates supplied category settings (empty name is Uncategorized).
func (s *Store) SetCategoryDefault(name string, display, overrideFilter *bool) error {
	_, err := s.db.Exec(`INSERT INTO project_category_defaults (name, display, override_filter)
		VALUES (?, COALESCE(?, 1), COALESCE(?, 0))
		ON CONFLICT(name) DO UPDATE SET
		display = COALESCE(?, display), override_filter = COALESCE(?, override_filter)`,
		name, display, overrideFilter, display, overrideFilter)
	if err != nil {
		return fmt.Errorf("set category display default: %w", err)
	}
	return nil
}

// CreateProject inserts a new project.
func (s *Store) CreateProject(p *Project) error {
	_, err := s.db.Exec(
		`INSERT INTO projects (id, name, status, moneypenny, paths, default_agent, default_system_prompt, created_at, updated_at, category)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.Status, p.Moneypenny, p.Paths, p.DefaultAgent, p.DefaultSystemPrompt, p.CreatedAt, p.UpdatedAt, p.Category,
	)
	if err != nil {
		return fmt.Errorf("create project %q: %w", p.Name, err)
	}
	return nil
}

// GetProject retrieves a project by ID first, then by name. Returns nil, nil if not found.
func (s *Store) GetProject(nameOrID string) (*Project, error) {
	row := s.db.QueryRow(
		`SELECT id, name, status, moneypenny, paths, default_agent, default_system_prompt, created_at, updated_at, category
		 FROM projects WHERE id = ?`, nameOrID,
	)
	p, err := scanProject(row)
	if err == nil {
		return p, nil
	}
	if err != sql.ErrNoRows {
		return nil, fmt.Errorf("get project %q: %w", nameOrID, err)
	}

	// Try by name.
	row = s.db.QueryRow(
		`SELECT id, name, status, moneypenny, paths, default_agent, default_system_prompt, created_at, updated_at, category
		 FROM projects WHERE name = ?`, nameOrID,
	)
	p, err = scanProject(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get project %q: %w", nameOrID, err)
	}
	return p, nil
}

// ListProjects returns projects, optionally filtered by status.
func (s *Store) ListProjects(statusFilter string) ([]*Project, error) {
	query := `SELECT p.id, p.name, p.status, p.moneypenny, p.paths, p.default_agent, p.default_system_prompt,
		p.created_at, p.updated_at, p.category, COALESCE(s.active, 0), COALESCE(s.completed, 0)
		FROM projects p LEFT JOIN (
			SELECT project_id, SUM(hem_status != 'completed') AS active, SUM(hem_status = 'completed') AS completed
			FROM sessions GROUP BY project_id
		) s ON s.project_id = p.id
		LEFT JOIN project_category_defaults c ON c.name = p.category`
	var args []interface{}
	if statusFilter != "" {
		query += " WHERE p.status = ?"
		args = append(args, statusFilter)
	}
	rows, err := s.db.Query(query+` ORDER BY c.sort_order IS NULL, c.sort_order,
		p.category, p.sort_order IS NULL, p.sort_order, p.name`, args...)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()

	var result []*Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.Status, &p.Moneypenny, &p.Paths, &p.DefaultAgent, &p.DefaultSystemPrompt, &p.CreatedAt, &p.UpdatedAt, &p.Category, &p.ActiveSessions, &p.CompletedSessions); err != nil {
			return nil, fmt.Errorf("scan project: %w", err)
		}
		result = append(result, &p)
	}
	return result, rows.Err()
}

// UpdateProject updates specified fields of a project. Only non-nil pointer fields are updated.
func (s *Store) UpdateProject(id string, name, status, moneypenny, paths, defaultAgent, defaultSystemPrompt, category *string) error {
	var sets []string
	var args []interface{}

	if category != nil {
		sets = append(sets, "sort_order = CASE WHEN category = ? THEN sort_order ELSE NULL END")
		args = append(args, *category)
		sets = append(sets, "category = ?")
		args = append(args, *category)
	}
	if name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *name)
	}
	if status != nil {
		sets = append(sets, "status = ?")
		args = append(args, *status)
	}
	if moneypenny != nil {
		sets = append(sets, "moneypenny = ?")
		args = append(args, *moneypenny)
	}
	if paths != nil {
		sets = append(sets, "paths = ?")
		args = append(args, *paths)
	}
	if defaultAgent != nil {
		sets = append(sets, "default_agent = ?")
		args = append(args, *defaultAgent)
	}
	if defaultSystemPrompt != nil {
		sets = append(sets, "default_system_prompt = ?")
		args = append(args, *defaultSystemPrompt)
	}

	if len(sets) == 0 {
		return nil
	}

	sets = append(sets, "updated_at = ?")
	args = append(args, time.Now())
	args = append(args, id)

	query := fmt.Sprintf("UPDATE projects SET %s WHERE id = ?", strings.Join(sets, ", "))
	_, err := s.db.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("update project %q: %w", id, err)
	}
	return nil
}

// DeleteProject removes a project by id.
func (s *Store) DeleteProject(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE sessions SET project_id = '' WHERE project_id = ?`, id); err != nil {
		return fmt.Errorf("unlinking sessions from project %q: %w", id, err)
	}
	if _, err := tx.Exec(`DELETE FROM project_artifacts WHERE project_id = ?`, id); err != nil {
		return fmt.Errorf("deleting artifacts for project %q: %w", id, err)
	}
	if _, err := tx.Exec(`DELETE FROM projects WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete project %q: %w", id, err)
	}
	return tx.Commit()
}

// SetSessionProject updates the project_id on a session.
func (s *Store) SetSessionProject(sessionID, projectID string) error {
	_, err := s.db.Exec(`UPDATE sessions SET project_id = ? WHERE session_id = ?`, projectID, sessionID)
	if err != nil {
		return fmt.Errorf("set session project %q: %w", sessionID, err)
	}
	return nil
}

// SetSessionHemStatus updates the hem_status on a session.
func (s *Store) SetSessionHemStatus(sessionID, hemStatus string) error {
	_, err := s.db.Exec(`UPDATE sessions SET hem_status = ? WHERE session_id = ?`, hemStatus, sessionID)
	if err != nil {
		return fmt.Errorf("set session hem_status %q: %w", sessionID, err)
	}
	return nil
}

// SetSessionReviewed updates the reviewed flag on a session.
func (s *Store) SetSessionReviewed(sessionID string, reviewed bool) error {
	_, err := s.db.Exec(`UPDATE sessions SET reviewed = ? WHERE session_id = ?`, boolToInt(reviewed), sessionID)
	if err != nil {
		return fmt.Errorf("set session reviewed %q: %w", sessionID, err)
	}
	return nil
}

func (s *Store) AcknowledgeVisible(sessionID string, revision, generation int64) (bool, error) {
	if revision < 0 || generation < 0 {
		return false, fmt.Errorf("invalid visible acknowledgement")
	}
	var reviewed int
	var observedGeneration, observedRevision sql.NullInt64
	if err := s.db.QueryRow(`SELECT reviewed, observed_generation, observed_revision FROM sessions WHERE session_id = ?`, sessionID).Scan(&reviewed, &observedGeneration, &observedRevision); err != nil {
		return false, fmt.Errorf("read visible acknowledgement %q: %w", sessionID, err)
	}
	if !observedGeneration.Valid || !observedRevision.Valid ||
		generation != observedGeneration.Int64 || revision < observedRevision.Int64 {
		return false, nil
	}
	res, err := s.db.Exec(`UPDATE sessions SET reviewed = 1,
		visible_revision = CASE WHEN visible_generation = ? THEN MAX(visible_revision, ?) ELSE ? END,
		visible_generation = ? WHERE session_id = ?
		AND observed_generation = ? AND observed_revision <= ?`,
		generation, revision, revision, generation, sessionID, generation, revision)
	if err != nil {
		return false, fmt.Errorf("acknowledge visible session %q: %w", sessionID, err)
	}
	count, err := res.RowsAffected()
	return reviewed == 0 && count > 0, err
}

// ProcessSessionResult surfaces each unseen main-session result once.
func (s *Store) ProcessSessionResult(sessionID, moneypenny string, revision, generation int64) (bool, error) {
	if revision <= 0 || generation <= 0 {
		return false, nil
	}
	res, err := s.db.Exec(`UPDATE sessions SET
		result_revision = ?, result_generation = ?,
		reviewed = CASE WHEN visible_generation = ? AND visible_revision >= ? THEN reviewed ELSE 0 END,
		observed_revision = CASE WHEN observed_generation = ? THEN MAX(COALESCE(observed_revision, 0), ?) ELSE ? END,
		observed_generation = ?
		WHERE session_id = ? AND moneypenny_name = ? AND parent_session_id = '' AND hem_status != 'completed'
		AND (result_generation < ? OR (result_generation = ? AND result_revision < ?))
		AND COALESCE(observed_generation, 0) <= ? AND visible_generation <= ?`,
		revision, generation, generation, revision, generation, revision, revision, generation,
		sessionID, moneypenny, generation, generation, revision, generation, generation)
	if err != nil {
		return false, fmt.Errorf("process completed result %q: %w", sessionID, err)
	}
	count, err := res.RowsAffected()
	return count > 0, err
}

// ObserveVisible records an authoritative server response without changing
// readiness. Only an explicit rendered acknowledgement may clear Ready.
func (s *Store) ObserveVisible(sessionID string, revision, generation int64) error {
	if revision < 0 || generation < 0 {
		return fmt.Errorf("invalid observed watermark")
	}
	_, err := s.db.Exec(`UPDATE sessions SET
		observed_revision = CASE WHEN observed_generation = ? THEN MAX(COALESCE(observed_revision, 0), ?) ELSE ? END,
		observed_generation = ? WHERE session_id = ?`,
		generation, revision, revision, generation, sessionID)
	return err
}

// ProcessScheduleReady marks a session unreviewed exactly once for each newer
// scheduled result marker. It returns true when the marker surfaced as Ready.
func (s *Store) ProcessScheduleReady(sessionID string, readyAt time.Time) (bool, error) {
	if readyAt.IsZero() {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin scheduled ready: %w", err)
	}
	defer tx.Rollback()

	var previous time.Time
	err = tx.QueryRow(`SELECT ready_at FROM processed_schedule_ready WHERE session_id = ?`, sessionID).Scan(&previous)
	if err != nil && err != sql.ErrNoRows {
		return false, fmt.Errorf("get scheduled ready: %w", err)
	}
	if !previous.IsZero() && !readyAt.After(previous) {
		return false, nil
	}
	if _, err := tx.Exec(`INSERT INTO processed_schedule_ready (session_id, ready_at) VALUES (?, ?) ON CONFLICT(session_id) DO UPDATE SET ready_at = excluded.ready_at`, sessionID, readyAt.UTC()); err != nil {
		return false, fmt.Errorf("record scheduled ready: %w", err)
	}
	if _, err := tx.Exec(`UPDATE sessions SET reviewed = 0 WHERE session_id = ?`, sessionID); err != nil {
		return false, fmt.Errorf("mark scheduled result ready: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit scheduled ready: %w", err)
	}
	return true, nil
}

// GetSessionHemStatus returns the hem_status for a session. Returns "" if not found.
func (s *Store) GetSessionHemStatus(sessionID string) (string, error) {
	var status string
	err := s.db.QueryRow(`SELECT hem_status FROM sessions WHERE session_id = ?`, sessionID).Scan(&status)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get session hem_status %q: %w", sessionID, err)
	}
	return status, nil
}

// scanProject scans a single row into a Project.
func scanProject(row *sql.Row) (*Project, error) {
	var p Project
	err := row.Scan(&p.ID, &p.Name, &p.Status, &p.Moneypenny, &p.Paths, &p.DefaultAgent, &p.DefaultSystemPrompt, &p.CreatedAt, &p.UpdatedAt, &p.Category)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ---------------------------------------------------------------------------
// Trait methods
// ---------------------------------------------------------------------------

// CreateTrait inserts a new trait.
func (s *Store) CreateTrait(t *Trait) error {
	_, err := s.db.Exec(
		`INSERT INTO traits (id, name, prompt, enabled_by_default, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		t.ID, t.Name, t.Prompt, boolToInt(t.EnabledByDefault), t.CreatedAt, t.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("create trait %q: %w", t.Name, err)
	}
	return nil
}

// GetTrait retrieves a trait by ID first, then by name. Returns nil, nil if not found.
func (s *Store) GetTrait(nameOrID string) (*Trait, error) {
	row := s.db.QueryRow(
		`SELECT id, name, prompt, enabled_by_default, created_at, updated_at FROM traits WHERE id = ?`, nameOrID,
	)
	t, err := scanTrait(row)
	if err == nil {
		return t, nil
	}
	if err != sql.ErrNoRows {
		return nil, fmt.Errorf("get trait %q: %w", nameOrID, err)
	}

	row = s.db.QueryRow(
		`SELECT id, name, prompt, enabled_by_default, created_at, updated_at FROM traits WHERE name = ?`, nameOrID,
	)
	t, err = scanTrait(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get trait %q: %w", nameOrID, err)
	}
	return t, nil
}

// ListTraits returns all traits ordered by name.
func (s *Store) ListTraits() ([]*Trait, error) {
	rows, err := s.db.Query(
		`SELECT id, name, prompt, enabled_by_default, created_at, updated_at FROM traits ORDER BY name`,
	)
	if err != nil {
		return nil, fmt.Errorf("list traits: %w", err)
	}
	defer rows.Close()

	var result []*Trait
	for rows.Next() {
		var t Trait
		var enabledByDefault int
		if err := rows.Scan(&t.ID, &t.Name, &t.Prompt, &enabledByDefault, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan trait: %w", err)
		}
		t.EnabledByDefault = enabledByDefault != 0
		result = append(result, &t)
	}
	return result, rows.Err()
}

// UpdateTrait updates specified fields of a trait. Only non-nil pointers are updated.
func (s *Store) UpdateTrait(id string, name, prompt *string, enabledByDefault *bool) error {
	var sets []string
	var args []interface{}

	if name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *name)
	}
	if prompt != nil {
		sets = append(sets, "prompt = ?")
		args = append(args, *prompt)
	}
	if enabledByDefault != nil {
		sets = append(sets, "enabled_by_default = ?")
		args = append(args, boolToInt(*enabledByDefault))
	}

	if len(sets) == 0 {
		return nil
	}

	sets = append(sets, "updated_at = ?")
	args = append(args, time.Now())
	args = append(args, id)

	query := fmt.Sprintf("UPDATE traits SET %s WHERE id = ?", strings.Join(sets, ", "))
	if _, err := s.db.Exec(query, args...); err != nil {
		return fmt.Errorf("update trait %q: %w", id, err)
	}
	return nil
}

// DeleteTrait removes a trait by id and clears any session mappings to it.
func (s *Store) DeleteTrait(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("delete trait %q: %w", id, err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM session_traits WHERE trait_id = ?`, id); err != nil {
		return fmt.Errorf("clearing session mappings for trait %q: %w", id, err)
	}
	if _, err := tx.Exec(`DELETE FROM traits WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete trait %q: %w", id, err)
	}
	return tx.Commit()
}

// SetSessionTraits replaces the set of traits mapped to a session.
func (s *Store) SetSessionTraits(sessionID string, traitIDs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("set session traits: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM session_traits WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("clearing session traits %q: %w", sessionID, err)
	}
	for _, tid := range traitIDs {
		if tid == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO session_traits (session_id, trait_id) VALUES (?, ?)`, sessionID, tid); err != nil {
			return fmt.Errorf("mapping session trait %q: %w", sessionID, err)
		}
	}
	return tx.Commit()
}

// GetSessionTraits returns the trait IDs mapped to a session, ordered by trait name.
func (s *Store) GetSessionTraits(sessionID string) ([]string, error) {
	rows, err := s.db.Query(
		`SELECT st.trait_id FROM session_traits st
		 JOIN traits t ON t.id = st.trait_id
		 WHERE st.session_id = ? ORDER BY t.name`, sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("get session traits %q: %w", sessionID, err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session trait: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SessionOwnsTrait reports whether a trait is assigned to the session.
// Assignment is the ownership boundary for agent-facing trait edits.
func (s *Store) SessionOwnsTrait(sessionID, traitID string) (bool, error) {
	var exists int
	err := s.db.QueryRow(
		`SELECT EXISTS(
			SELECT 1 FROM session_traits
			WHERE session_id = ? AND trait_id = ?
		)`,
		sessionID, traitID,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check trait ownership for session %q: %w", sessionID, err)
	}
	return exists != 0, nil
}

func scanTrait(row *sql.Row) (*Trait, error) {
	var t Trait
	var enabledByDefault int
	err := row.Scan(&t.ID, &t.Name, &t.Prompt, &enabledByDefault, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, err
	}
	t.EnabledByDefault = enabledByDefault != 0
	return &t, nil
}

// ---------------------------------------------------------------------------
// migrateSchema runs ALTER TABLE statements for existing databases,
// ignoring "duplicate column name" errors.
func (s *Store) migrateSchema() error {
	migrations := []string{
		`ALTER TABLE sessions ADD COLUMN result_revision INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sessions ADD COLUMN result_generation INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE projects ADD COLUMN sort_order INTEGER`,
		`ALTER TABLE project_category_defaults ADD COLUMN sort_order INTEGER`,
		`ALTER TABLE project_category_defaults ADD COLUMN override_filter INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE projects ADD COLUMN category TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN hem_status TEXT NOT NULL DEFAULT 'active'`,
		`ALTER TABLE sessions ADD COLUMN reviewed INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE sessions ADD COLUMN parent_session_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE moneypennies ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE moneypennies ADD COLUMN mi6_server_fingerprint TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN callback_prompt TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE traits ADD COLUMN enabled_by_default INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sessions ADD COLUMN nick TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN visible_revision INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sessions ADD COLUMN visible_generation INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sessions ADD COLUMN observed_revision INTEGER`,
		`ALTER TABLE sessions ADD COLUMN observed_generation INTEGER`,
	}
	for _, m := range migrations {
		_, err := s.db.Exec(m)
		if err != nil {
			// Ignore "duplicate column name" errors.
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return err
		}
	}
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS invocation_reply_leases (
			invoked_session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
			invoker_session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (invoked_session_id, invoker_session_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_invocation_reply_leases_invoker
			ON invocation_reply_leases(invoker_session_id)`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			return fmt.Errorf("apply invocation reply lease migration: %w", err)
		}
	}
	return nil
}

// GrantInvocationReplyLease allows an independently invoked session to send
// exactly one callback to the invoking session.
func (s *Store) GrantInvocationReplyLease(invokedSessionID, invokerSessionID string) error {
	if invokedSessionID == invokerSessionID {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO invocation_reply_leases (invoked_session_id, invoker_session_id)
		VALUES (?, ?)
		ON CONFLICT(invoked_session_id, invoker_session_id) DO NOTHING`,
		invokedSessionID, invokerSessionID)
	if err != nil {
		return fmt.Errorf("grant invocation reply lease: %w", err)
	}
	return nil
}

// HasInvocationReplyLease reports whether an invocation permits a one-time
// reply from invokedSessionID back to invokerSessionID.
func (s *Store) HasInvocationReplyLease(invokedSessionID, invokerSessionID string) (bool, error) {
	var found int
	err := s.db.QueryRow(`
		SELECT 1 FROM invocation_reply_leases
		WHERE invoked_session_id = ? AND invoker_session_id = ?`,
		invokedSessionID, invokerSessionID).Scan(&found)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check invocation reply lease: %w", err)
	}
	return true, nil
}

// ConsumeInvocationReplyLease deletes a used invocation callback lease.
func (s *Store) ConsumeInvocationReplyLease(invokedSessionID, invokerSessionID string) error {
	_, err := s.db.Exec(`
		DELETE FROM invocation_reply_leases
		WHERE invoked_session_id = ? AND invoker_session_id = ?`,
		invokedSessionID, invokerSessionID)
	if err != nil {
		return fmt.Errorf("consume invocation reply lease: %w", err)
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
