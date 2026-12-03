// Package store keeps ProxyLLM's settings in SQLite: UI users and sessions,
// model providers and their models, MCP servers, API keys and the MCP servers
// each key may use.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a looked-up row does not exist.
var ErrNotFound = errors.New("not found")

// ServerNameRe is the allowed MCP server name. Tool names are exposed as
// "<server>-<tool>", so a server name never contains "-".
var ServerNameRe = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// ReservedServerName is the built-in memory MCP server; external servers
// cannot take it.
const ReservedServerName = "memory"

// AdminServerName is the built-in server that lets a model manage memory
// settings and experts; external servers cannot take it either.
const AdminServerName = "admin"

// legacyOpenRouterKey is the settings row where versions before 1.0 kept the
// OpenRouter key; it is moved into a provider on upgrade.
const legacyOpenRouterKey = "openrouter_api_key"

const schema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY,
	username TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS mcp_servers (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	url TEXT NOT NULL,
	token TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS mcp_tools_off (
	server_id INTEGER NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
	tool TEXT NOT NULL,
	PRIMARY KEY (server_id, tool)
);
CREATE TABLE IF NOT EXISTS providers (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	type TEXT NOT NULL,
	base_url TEXT NOT NULL,
	api_key TEXT NOT NULL DEFAULT '',
	model_prefix TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	new_models_enabled INTEGER NOT NULL DEFAULT 0,
	fetched_at INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS models (
	id INTEGER PRIMARY KEY,
	provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
	upstream_id TEXT NOT NULL,
	exposed_id TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT '',
	context_length INTEGER NOT NULL DEFAULT 0,
	price_prompt TEXT NOT NULL DEFAULT '',
	price_completion TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	available INTEGER NOT NULL DEFAULT 1,
	first_seen INTEGER NOT NULL,
	updated INTEGER NOT NULL,
	UNIQUE (provider_id, upstream_id)
);
CREATE TABLE IF NOT EXISTS api_keys (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	key_hash TEXT NOT NULL UNIQUE,
	hint TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	created INTEGER NOT NULL,
	last_used INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS api_key_mcp (
	key_id INTEGER NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
	server_id INTEGER NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
	PRIMARY KEY (key_id, server_id)
);
CREATE TABLE IF NOT EXISTS api_key_experts (
	key_id INTEGER NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
	expert TEXT NOT NULL,
	PRIMARY KEY (key_id, expert)
);
`

// Store is the SQLite-backed settings store.
type Store struct {
	db *sql.DB
}

// User is a UI account.
type User struct {
	ID           int64
	Username     string
	PasswordHash string
	MustChange   bool // must set a new password before using the UI
	Created      time.Time
}

// MCPServer is an upstream MCP server the gateway exposes.
type MCPServer struct {
	ID      int64
	Name    string
	URL     string
	Token   string
	Enabled bool
	// DisabledTools are the upstream names of the tools the gateway hides
	// (sorted); a tool the server adds later is on.
	DisabledTools []string
}

// ToolOff reports whether the gateway hides the server's tool name.
func (m MCPServer) ToolOff(name string) bool {
	_, found := slices.BinarySearch(m.DisabledTools, name)
	return found
}

// APIKey is a client key; only its hash is stored.
type APIKey struct {
	ID       int64
	Name     string
	Hint     string // first characters of the key, for recognising it in the UI
	Enabled  bool
	Created  time.Time
	LastUsed time.Time
	Servers  []int64 // MCP servers this key may use
	// MemoryExperts are the memory experts of the key's chats: each reads
	// them (adds its facts) and learns from them. None turns memory off for
	// the key.
	MemoryExperts []string
	// MemoryTools shows the built-in "memory" MCP server to the key (it works
	// on MemoryExperts).
	MemoryTools bool
	// AdminTools shows the built-in "admin" MCP server to the key: the model
	// may change memory settings and create or edit experts (logged, with
	// revert in the UI).
	AdminTools bool
}

// Open opens (creating if needed) the database at path and applies the schema.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: tiny write volume, no lock contention, least memory.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate brings databases created by older versions up to date.
func migrate(db *sql.DB) error {
	for _, c := range []struct{ table, column, def string }{
		{"users", "must_change", "INTEGER NOT NULL DEFAULT 0"},
		{"api_keys", "memory_tools", "INTEGER NOT NULL DEFAULT 0"},
		{"api_keys", "admin_tools", "INTEGER NOT NULL DEFAULT 0"},
		{"models", "input_modalities", "TEXT NOT NULL DEFAULT ''"},
		{"models", "output_modalities", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := addColumn(db, c.table, c.column, c.def); err != nil {
			return err
		}
	}
	// 1.0–1.1 gave a key one memory "bank" in api_keys.memory_bank (banks
	// are experts now, and a key may have several): it moves to
	// api_key_experts. The old name appears only here.
	var hasBank int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('api_keys') WHERE name = 'memory_bank'`).Scan(&hasBank); err != nil {
		return err
	}
	if hasBank > 0 {
		for _, q := range []string{
			`INSERT OR IGNORE INTO api_key_experts(key_id, expert) SELECT id, memory_bank FROM api_keys WHERE memory_bank != ''`,
			`ALTER TABLE api_keys DROP COLUMN memory_bank`,
		} {
			if _, err := db.Exec(q); err != nil {
				return fmt.Errorf("move key memory experts: %w", err)
			}
		}
	}
	// 0.x kept one OpenRouter key in settings: it becomes the provider
	// "openrouter" (its models are fetched by the app after start).
	var key string
	err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, legacyOpenRouterKey).Scan(&key)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if key != "" {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM providers WHERE name = 'openrouter'`).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`INSERT INTO providers(name, type, base_url, api_key, model_prefix, enabled, new_models_enabled, created)
				VALUES('openrouter', ?, ?, ?, '', 1, 0, ?)`, ProviderOpenRouter, OpenRouterURL, key, time.Now().Unix()); err != nil {
				return err
			}
		}
		if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, legacyOpenRouterKey); err != nil {
			return err
		}
	}
	return nil
}

func addColumn(db *sql.DB, table, column, def string) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, def))
	return err
}

// LegacyAliases returns the model aliases of a 0.x database (name → model),
// or nil when there are none. The app reads the memory aliases from it once.
func (s *Store) LegacyAliases(ctx context.Context) (map[string]string, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'aliases'`).Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, model FROM aliases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, model string
		if err := rows.Scan(&name, &model); err != nil {
			return nil, err
		}
		out[name] = model
	}
	return out, rows.Err()
}

// DropLegacyAliases removes the 0.x aliases table.
func (s *Store) DropLegacyAliases(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DROP TABLE IF EXISTS aliases`)
	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB returns the underlying database, for packages that keep their own
// tables in it (providers and models).
func (s *Store) DB() *sql.DB { return s.db }

// Setting returns a setting value, or "" when unset.
func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetSetting stores a setting value.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// --- users and sessions ---

// CountUsers returns how many UI accounts exist.
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// CreateUser adds a UI account with an already hashed password.
func (s *Store) CreateUser(ctx context.Context, username, passwordHash string, mustChange bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO users(username, password_hash, must_change, created) VALUES(?, ?, ?, ?)`,
		username, passwordHash, mustChange, time.Now().Unix())
	return err
}

// UserByName looks a UI account up by username.
func (s *Store) UserByName(ctx context.Context, username string) (User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, must_change, created FROM users WHERE username = ?`, username))
}

// UserByID looks a UI account up by id.
func (s *Store) UserByID(ctx context.Context, id int64) (User, error) {
	return s.scanUser(s.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, must_change, created FROM users WHERE id = ?`, id))
}

func (s *Store) scanUser(row *sql.Row) (User, error) {
	var u User
	var created int64
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.MustChange, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	u.Created = time.Unix(created, 0)
	return u, err
}

// Users lists UI accounts.
func (s *Store) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, username, created FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var created int64
		if err := rows.Scan(&u.ID, &u.Username, &created); err != nil {
			return nil, err
		}
		u.Created = time.Unix(created, 0)
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetPassword replaces a user's password hash and ends their sessions.
// mustChange forces a new password at the next login.
func (s *Store) SetPassword(ctx context.Context, id int64, passwordHash string, mustChange bool) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash = ?, must_change = ? WHERE id = ?`,
		passwordHash, mustChange, id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id)
	return err
}

// DeleteUser removes a UI account (its sessions go with it).
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	return err
}

// CreateSession stores a session token hash for a user.
func (s *Store) CreateSession(ctx context.Context, tokenHash string, userID int64, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions(token_hash, user_id, expires) VALUES(?, ?, ?)`,
		tokenHash, userID, expires.Unix())
	return err
}

// SessionUser returns the user of a live session.
func (s *Store) SessionUser(ctx context.Context, tokenHash string) (User, error) {
	var userID int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id FROM sessions WHERE token_hash = ? AND expires > ?`,
		tokenHash, time.Now().Unix()).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	return s.UserByID(ctx, userID)
}

// DeleteSession ends a session.
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// PurgeSessions drops expired sessions.
func (s *Store) PurgeSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires <= ?`, time.Now().Unix())
	return err
}

// --- MCP servers ---

// MCPServers lists all MCP servers.
func (s *Store) MCPServers(ctx context.Context) ([]MCPServer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, url, token, enabled FROM mcp_servers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPServer
	for rows.Next() {
		var m MCPServer
		if err := rows.Scan(&m.ID, &m.Name, &m.URL, &m.Token, &m.Enabled); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	off, err := s.toolsOff(ctx, 0)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].DisabledTools = off[out[i].ID]
	}
	return out, nil
}

// toolsOff returns the disabled tools of one server (id), or of every server
// (id 0), by server id, each list sorted.
func (s *Store) toolsOff(ctx context.Context, id int64) (map[int64][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT server_id, tool FROM mcp_tools_off WHERE ? = 0 OR server_id = ? ORDER BY server_id, tool`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]string{}
	for rows.Next() {
		var sid int64
		var tool string
		if err := rows.Scan(&sid, &tool); err != nil {
			return nil, err
		}
		out[sid] = append(out[sid], tool)
	}
	return out, rows.Err()
}

// SetMCPServerDisabledTools replaces the list of a server's tools the
// gateway hides.
func (s *Store) SetMCPServerDisabledTools(ctx context.Context, id int64, tools []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_tools_off WHERE server_id = ?`, id); err != nil {
		return err
	}
	for _, t := range tools {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mcp_tools_off(server_id, tool) VALUES(?, ?)`, id, t); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MCPServer returns one MCP server by id.
func (s *Store) MCPServer(ctx context.Context, id int64) (MCPServer, error) {
	var m MCPServer
	err := s.db.QueryRowContext(ctx, `SELECT id, name, url, token, enabled FROM mcp_servers WHERE id = ?`, id).
		Scan(&m.ID, &m.Name, &m.URL, &m.Token, &m.Enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	off, err := s.toolsOff(ctx, id)
	m.DisabledTools = off[id]
	return m, err
}

// ClearMCPServerToken removes a server's bearer token.
func (s *Store) ClearMCPServerToken(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE mcp_servers SET token = '' WHERE id = ?`, id)
	return err
}

// SaveMCPServer inserts (ID 0) or updates an MCP server. An empty token on
// update keeps the stored one.
func (s *Store) SaveMCPServer(ctx context.Context, m MCPServer) (int64, error) {
	if !ServerNameRe.MatchString(m.Name) {
		return 0, fmt.Errorf("server name must match %s", ServerNameRe)
	}
	if m.Name == ReservedServerName || m.Name == AdminServerName {
		return 0, fmt.Errorf("server name %q is reserved for a built-in server", m.Name)
	}
	if m.ID == 0 {
		res, err := s.db.ExecContext(ctx, `INSERT INTO mcp_servers(name, url, token, enabled, created) VALUES(?, ?, ?, ?, ?)`,
			m.Name, m.URL, m.Token, m.Enabled, time.Now().Unix())
		if err != nil {
			return 0, err
		}
		return res.LastInsertId()
	}
	if m.Token == "" {
		_, err := s.db.ExecContext(ctx, `UPDATE mcp_servers SET name = ?, url = ?, enabled = ? WHERE id = ?`,
			m.Name, m.URL, m.Enabled, m.ID)
		return m.ID, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE mcp_servers SET name = ?, url = ?, token = ?, enabled = ? WHERE id = ?`,
		m.Name, m.URL, m.Token, m.Enabled, m.ID)
	return m.ID, err
}

// SetMCPServerEnabled switches an MCP server on or off for everyone.
func (s *Store) SetMCPServerEnabled(ctx context.Context, id int64, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE mcp_servers SET enabled = ? WHERE id = ?`, enabled, id)
	return err
}

// DeleteMCPServer removes an MCP server and every key's permission for it.
func (s *Store) DeleteMCPServer(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM mcp_servers WHERE id = ?`, id)
	return err
}

// --- API keys ---

// CreateAPIKey stores a new key by its hash and returns its id.
func (s *Store) CreateAPIKey(ctx context.Context, name, keyHash, hint string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO api_keys(name, key_hash, hint, enabled, created) VALUES(?, ?, ?, 1, ?)`,
		name, keyHash, hint, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// APIKeyByHash returns an API key by the hash of its value, with its servers.
func (s *Store) APIKeyByHash(ctx context.Context, keyHash string) (APIKey, error) {
	var k APIKey
	var created, lastUsed int64
	err := s.db.QueryRowContext(ctx, `SELECT id, name, hint, enabled, created, last_used, memory_tools, admin_tools FROM api_keys WHERE key_hash = ?`, keyHash).
		Scan(&k.ID, &k.Name, &k.Hint, &k.Enabled, &created, &lastUsed, &k.MemoryTools, &k.AdminTools)
	if errors.Is(err, sql.ErrNoRows) {
		return k, ErrNotFound
	}
	if err != nil {
		return k, err
	}
	k.Created, k.LastUsed = time.Unix(created, 0), time.Unix(lastUsed, 0)
	if k.Servers, err = s.keyServers(ctx, k.ID); err != nil {
		return k, err
	}
	k.MemoryExperts, err = s.keyExperts(ctx, k.ID)
	return k, err
}

// APIKeys lists API keys with their servers.
func (s *Store) APIKeys(ctx context.Context) ([]APIKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, hint, enabled, created, last_used, memory_tools, admin_tools FROM api_keys ORDER BY name, id`)
	if err != nil {
		return nil, err
	}
	var out []APIKey
	for rows.Next() {
		var k APIKey
		var created, lastUsed int64
		if err := rows.Scan(&k.ID, &k.Name, &k.Hint, &k.Enabled, &created, &lastUsed, &k.MemoryTools, &k.AdminTools); err != nil {
			rows.Close()
			return nil, err
		}
		k.Created, k.LastUsed = time.Unix(created, 0), time.Unix(lastUsed, 0)
		out = append(out, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Servers, err = s.keyServers(ctx, out[i].ID); err != nil {
			return nil, err
		}
		if out[i].MemoryExperts, err = s.keyExperts(ctx, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) keyServers(ctx context.Context, keyID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT server_id FROM api_key_mcp WHERE key_id = ? ORDER BY server_id`, keyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SetAPIKeyServers replaces the set of MCP servers a key may use.
func (s *Store) SetAPIKeyServers(ctx context.Context, keyID int64, serverIDs []int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM api_key_mcp WHERE key_id = ?`, keyID); err != nil {
		return err
	}
	for _, id := range serverIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO api_key_mcp(key_id, server_id) VALUES(?, ?)`, keyID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) keyExperts(ctx context.Context, keyID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT expert FROM api_key_experts WHERE key_id = ? ORDER BY expert`, keyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SetAPIKeyMemory replaces a key's memory experts (none: memory off for the
// key) and sets whether it sees the built-in memory MCP server.
func (s *Store) SetAPIKeyMemory(ctx context.Context, id int64, experts []string, tools bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM api_key_experts WHERE key_id = ?`, id); err != nil {
		return err
	}
	for _, e := range experts {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO api_key_experts(key_id, expert) VALUES(?, ?)`, id, e); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET memory_tools = ? WHERE id = ?`, tools && len(experts) > 0, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveMemoryExpert takes a deleted expert away from every key; a key left
// without experts loses the memory MCP server too.
func (s *Store) RemoveMemoryExpert(ctx context.Context, expert string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM api_key_experts WHERE expert = ?`, expert); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET memory_tools = 0
		WHERE id NOT IN (SELECT key_id FROM api_key_experts)`); err != nil {
		return err
	}
	return tx.Commit()
}

// SetAPIKeyAdmin sets whether a key sees the built-in admin MCP server.
func (s *Store) SetAPIKeyAdmin(ctx context.Context, id int64, on bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE api_keys SET admin_tools = ? WHERE id = ?`, on, id)
	return err
}

// SetAPIKeyEnabled switches a key on or off.
func (s *Store) SetAPIKeyEnabled(ctx context.Context, id int64, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE api_keys SET enabled = ? WHERE id = ?`, enabled, id)
	return err
}

// DeleteAPIKey removes a key.
func (s *Store) DeleteAPIKey(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ?`, id)
	return err
}

// TouchAPIKey records when a key was last used.
func (s *Store) TouchAPIKey(ctx context.Context, id int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE api_keys SET last_used = ? WHERE id = ?`, at.Unix(), id)
	return err
}

// APIKeyExists reports whether a key with this hash is stored.
func (s *Store) APIKeyExists(ctx context.Context, keyHash string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_keys WHERE key_hash = ?`, keyHash).Scan(&n)
	return n > 0, err
}
