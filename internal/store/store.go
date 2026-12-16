package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

type APIKey struct {
	ID              int64     `json:"id"`
	Secret          string    `json:"secret"`
	Name            string    `json:"name"`
	DailyTokenLimit int64     `json:"daily_token_limit"`
	Disabled        bool      `json:"disabled"`
	CreatedAt       time.Time `json:"created_at"`
}

type RequestLog struct {
	KeySecret        string
	Provider         string
	Account          string
	Model            string
	Status           string
	PromptTokens     int
	CompletionTokens int
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS api_keys (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  secret TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  daily_token_limit INTEGER NOT NULL DEFAULT 0,
  disabled INTEGER NOT NULL DEFAULT 0,
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS request_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  key_secret TEXT NOT NULL,
  provider TEXT NOT NULL,
  account TEXT NOT NULL,
  model TEXT NOT NULL,
  status TEXT NOT NULL,
  prompt_tokens INTEGER NOT NULL DEFAULT 0,
  completion_tokens INTEGER NOT NULL DEFAULT 0,
  ts TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_request_log_key_ts ON request_log (key_secret, ts);
CREATE INDEX IF NOT EXISTS idx_request_log_ts ON request_log (ts);
CREATE TABLE IF NOT EXISTS checkin_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  provider TEXT NOT NULL,
  account TEXT NOT NULL,
  status TEXT NOT NULL,
  detail TEXT NOT NULL,
  day TEXT NOT NULL,
  ts TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS provider_creds (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated TIMESTAMP NOT NULL
);
CREATE TABLE IF NOT EXISTS token_ledger (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  vendor TEXT NOT NULL,
  base_url TEXT NOT NULL,
  model_id TEXT NOT NULL,
  api_key TEXT NOT NULL,
  note TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);`)
	return err
}

// provider_creds KV: lets adapters (e.g. qoder) reuse sign-in results
// across processes instead of exchanging a new session every start.

func (s *Store) GetCred(key string) (string, bool) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM provider_creds WHERE key=?`, key).Scan(&v)
	if err != nil {
		return "", false
	}
	return v, true
}

func (s *Store) SetCred(key, value string) {
	_, _ = s.db.Exec(`INSERT INTO provider_creds(key,value,updated) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated=excluded.updated`,
		key, value, time.Now())
}

func NewSecret() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "sk-ft-" + hex.EncodeToString(b)
}

func (s *Store) CreateKey(name string, dailyTokenLimit int64) (*APIKey, error) {
	secret := NewSecret()
	res, err := s.db.Exec(`INSERT INTO api_keys(secret,name,daily_token_limit) VALUES(?,?,?)`,
		secret, name, dailyTokenLimit)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &APIKey{ID: id, Secret: secret, Name: name, DailyTokenLimit: dailyTokenLimit, CreatedAt: time.Now()}, nil
}

func (s *Store) ListKeys() ([]APIKey, error) {
	rows, err := s.db.Query(`SELECT id,secret,name,daily_token_limit,disabled,created_at FROM api_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		var k APIKey
		var disabled int
		if err := rows.Scan(&k.ID, &k.Secret, &k.Name, &k.DailyTokenLimit, &disabled, &k.CreatedAt); err != nil {
			return nil, err
		}
		k.Disabled = disabled != 0
		out = append(out, k)
	}
	return out, nil
}

func (s *Store) RevokeKey(id int64) error {
	_, err := s.db.Exec(`DELETE FROM api_keys WHERE id=?`, id)
	return err
}

func (s *Store) GetKeyBySecret(secret string) (*APIKey, error) {
	var k APIKey
	var disabled int
	err := s.db.QueryRow(`SELECT id,name,daily_token_limit,disabled FROM api_keys WHERE secret=?`, secret).
		Scan(&k.ID, &k.Name, &k.DailyTokenLimit, &disabled)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k.Secret = secret
	k.Disabled = disabled != 0
	return &k, nil
}

// TokensUsedToday implements the per-key daily budget that makes a shared sk safe.
func (s *Store) TokensUsedToday(secret string) (int64, error) {
	dayStart := startOfDay(time.Now())
	var used sql.NullInt64
	err := s.db.QueryRow(`SELECT SUM(prompt_tokens+completion_tokens) FROM request_log
		WHERE key_secret=? AND ts>=?`, secret, dayStart).Scan(&used)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	if used.Valid {
		return used.Int64, nil
	}
	return 0, nil
}

func (s *Store) LogRequest(r RequestLog) {
	_, _ = s.db.Exec(`INSERT INTO request_log(key_secret,provider,account,model,status,prompt_tokens,completion_tokens,ts)
		VALUES(?,?,?,?,?,?,?,?)`, r.KeySecret, r.Provider, r.Account, r.Model, r.Status,
		r.PromptTokens, r.CompletionTokens, time.Now())
}

func (s *Store) LogCheckin(provider, account, status, detail string) {
	_, _ = s.db.Exec(`INSERT INTO checkin_log(provider,account,status,detail,day,ts) VALUES(?,?,?,?,?,?)`,
		provider, account, status, detail, time.Now().Format("2006-01-02"), time.Now())
}

// HasCheckinToday is the dedupe that makes the scheduler idempotent.
func (s *Store) HasCheckinToday(provider, account string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM checkin_log WHERE provider=? AND account=? AND day=? AND status='ok'`,
		provider, account, time.Now().Format("2006-01-02")).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func startOfDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// ---- desktop control-plane queries ----

type DailyTotal struct {
	Day    string `json:"day"`
	Reqs   int64  `json:"reqs"`
	Tokens int64  `json:"tokens"`
}

// DailyTotals walks day windows in Go; date(ts) in SQL would use UTC and
// shift the boundary of "today" for local-time rows.
func (s *Store) DailyTotals(days int) ([]DailyTotal, error) {
	out := make([]DailyTotal, 0, days)
	start := startOfDay(time.Now()).AddDate(0, 0, -(days - 1))
	for i := 0; i < days; i++ {
		lo := start.AddDate(0, 0, i)
		hi := lo.AddDate(0, 0, 1)
		var t DailyTotal
		t.Day = lo.Format("2006-01-02")
		err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(prompt_tokens+completion_tokens),0)
			FROM request_log WHERE ts>=? AND ts<?`, lo, hi).Scan(&t.Reqs, &t.Tokens)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

type RequestLogRow struct {
	ID               int64     `json:"id"`
	KeySecret        string    `json:"key_secret"`
	Provider         string    `json:"provider"`
	Account          string    `json:"account"`
	Model            string    `json:"model"`
	Status           string    `json:"status"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	Ts               time.Time `json:"ts"`
}

func (s *Store) ListRequestLogs(limit, offset int) ([]RequestLogRow, error) {
	rows, err := s.db.Query(`SELECT id,key_secret,provider,account,model,status,prompt_tokens,completion_tokens,ts
		FROM request_log ORDER BY id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RequestLogRow
	for rows.Next() {
		var r RequestLogRow
		if err := rows.Scan(&r.ID, &r.KeySecret, &r.Provider, &r.Account, &r.Model, &r.Status,
			&r.PromptTokens, &r.CompletionTokens, &r.Ts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type CheckinLogRow struct {
	ID       int64     `json:"id"`
	Provider string    `json:"provider"`
	Account  string    `json:"account"`
	Status   string    `json:"status"`
	Detail   string    `json:"detail"`
	Day      string    `json:"day"`
	Ts       time.Time `json:"ts"`
}

func (s *Store) ListCheckinLogs(limit, offset int) ([]CheckinLogRow, error) {
	rows, err := s.db.Query(`SELECT id,provider,account,status,detail,day,ts
		FROM checkin_log ORDER BY id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CheckinLogRow
	for rows.Next() {
		var r CheckinLogRow
		if err := rows.Scan(&r.ID, &r.Provider, &r.Account, &r.Status, &r.Detail, &r.Day, &r.Ts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestCheckin returns the most recent check-in row for a provider,
// used by the balance panel to describe providers without a quota API.
func (s *Store) LatestCheckin(provider string) (status, detail, day string, ok bool) {
	err := s.db.QueryRow(`SELECT status,detail,day FROM checkin_log WHERE provider=? ORDER BY id DESC LIMIT 1`,
		provider).Scan(&status, &detail, &day)
	if err != nil {
		return "", "", "", false
	}
	return status, detail, day, true
}

// ---- token ledger: vendor baseurl / modelid / sk registry ----

type LedgerEntry struct {
	ID        int64     `json:"id"`
	Vendor    string    `json:"vendor"`
	BaseURL   string    `json:"base_url"`
	ModelID   string    `json:"model_id"`
	APIKey    string    `json:"api_key"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *Store) ListLedger() ([]LedgerEntry, error) {
	rows, err := s.db.Query(`SELECT id,vendor,base_url,model_id,api_key,note,created_at,updated_at
		FROM token_ledger ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		if err := rows.Scan(&e.ID, &e.Vendor, &e.BaseURL, &e.ModelID, &e.APIKey, &e.Note, &e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) CreateLedger(vendor, baseURL, modelID, apiKey, note string) (*LedgerEntry, error) {
	now := time.Now()
	res, err := s.db.Exec(`INSERT INTO token_ledger(vendor,base_url,model_id,api_key,note,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?)`, vendor, baseURL, modelID, apiKey, note, now, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &LedgerEntry{ID: id, Vendor: vendor, BaseURL: baseURL, ModelID: modelID,
		APIKey: apiKey, Note: note, CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Store) UpdateLedger(id int64, vendor, baseURL, modelID, apiKey, note string) error {
	_, err := s.db.Exec(`UPDATE token_ledger
		SET vendor=?, base_url=?, model_id=?, api_key=?, note=?, updated_at=? WHERE id=?`,
		vendor, baseURL, modelID, apiKey, note, time.Now(), id)
	return err
}

func (s *Store) DeleteLedger(id int64) error {
	_, err := s.db.Exec(`DELETE FROM token_ledger WHERE id=?`, id)
	return err
}
