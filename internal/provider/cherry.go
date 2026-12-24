package provider

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"

	"freetokens/internal/types"
)

// Cherry bridges the Cherry Studio desktop app's built-in "Unified API
// Gateway". Cherry Studio can expose both its cloud providers and locally
// configured providers behind an OpenAI-compatible HTTP server, so the whole
// app becomes one free upstream. The gateway settings (enabled, host, port,
// API key) live in the app's SQLite `preference` table; reading them per call
// means starting the gateway or regenerating its key in Cherry Studio is
// picked up without touching the freetokens config. Chat translation is
// delegated to OpenAIApp.
type CherryConfig struct {
	ID       string            `json:"id"`
	BaseURL  string            `json:"base_url"` // default http://<host>:<port>/v1 from Cherry settings
	ModelMap map[string]string `json:"model_map"`
	DBPath   string            `json:"db_path"` // cherrystudio.sqlite path; default per-OS app data dir
}

type Cherry struct {
	cfg CherryConfig
}

func NewCherry(cfg CherryConfig) *Cherry {
	if cfg.DBPath == "" {
		cfg.DBPath = defaultCherryDBPath()
	}
	return &Cherry{cfg: cfg}
}

func (p *Cherry) ID() string   { return p.cfg.ID }
func (p *Cherry) Kind() string { return "cherry" }

// defaultCherryDBPath locates Cherry Studio's main SQLite database inside the
// app's user-data directory.
func defaultCherryDBPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "CherryStudio", "Data", "cherrystudio.sqlite")
	case "windows":
		if appdata := os.Getenv("APPDATA"); appdata != "" {
			return filepath.Join(appdata, "CherryStudio", "Data", "cherrystudio.sqlite")
		}
		return filepath.Join(home, "AppData", "Roaming", "CherryStudio", "Data", "cherrystudio.sqlite")
	default:
		return filepath.Join(home, ".config", "CherryStudio", "Data", "cherrystudio.sqlite")
	}
}

// cherryGateway is the API gateway subset read from Cherry Studio's settings.
type cherryGateway struct {
	Enabled bool
	Host    string
	Port    int
	Key     string
}

func (g cherryGateway) baseURL() string {
	if g.Host == "" {
		g.Host = "127.0.0.1"
	}
	if g.Port == 0 {
		g.Port = 23333
	}
	return fmt.Sprintf("http://%s:%d/v1", g.Host, g.Port)
}

// resolve returns the OpenAIApp to use for this call plus the account carrying
// the gateway key. Precedence: explicit config base_url > Cherry settings;
// explicit account key > Cherry settings.
func (p *Cherry) resolve(acc *Account) (*OpenAIApp, *Account, error) {
	base := p.cfg.BaseURL
	var key string
	if acc != nil {
		if acc.APIKey != "" {
			key = acc.APIKey
		}
		if acc.Token != "" {
			key = acc.Token
		}
	}

	if base == "" || key == "" {
		g, err := readCherryGateway(p.cfg.DBPath)
		if err != nil {
			return nil, nil, err
		}
		if base == "" {
			if !g.Enabled {
				return nil, nil, fmt.Errorf("%w: Cherry Studio API Gateway is disabled; enable it in Cherry Studio settings > API Gateway", ErrAuth)
			}
			base = g.baseURL()
		}
		if key == "" {
			key = g.Key
		}
	}
	if key == "" {
		return nil, nil, fmt.Errorf("%w: Cherry Studio API Gateway has no API key; open Cherry Studio settings > API Gateway to generate one", ErrAuth)
	}

	inner := NewOpenAIApp(OpenAIAppConfig{ID: p.cfg.ID, BaseURL: base, ModelMap: p.cfg.ModelMap})
	resolved := &Account{APIKey: key}
	if acc != nil {
		resolved.Name = acc.Name
		resolved.Headers = acc.Headers
	}
	return inner, resolved, nil
}

func (p *Cherry) Models(ctx context.Context, acc *Account) ([]string, error) {
	inner, resolved, err := p.resolve(acc)
	if err != nil {
		return nil, err
	}
	return inner.Models(ctx, resolved)
}

// ModelsDetailed exposes the gateway's display names and marks free models.
// Cherry's gateway only returns id/object/created/owned_by; free credit models
// carry a "(free)" suffix or ":free" prefix in their id, as in Cherry Studio.
func (p *Cherry) ModelsDetailed(ctx context.Context, acc *Account) ([]ModelDesc, error) {
	inner, resolved, err := p.resolve(acc)
	if err != nil {
		return nil, err
	}
	ids, err := inner.Models(ctx, resolved)
	if err != nil {
		return nil, err
	}
	descs := make([]ModelDesc, 0, len(ids))
	for _, id := range ids {
		descs = append(descs, ModelDesc{
			Name:        id,
			DisplayName: cherryDisplayName(id),
			Free:        cherryModelFree(id),
		})
	}
	return descs, nil
}

func cherryModelFree(id string) bool {
	name := strings.ToLower(id)
	if idx := strings.LastIndex(name, ":"); idx >= 0 {
		name = name[idx+1:]
	}
	return strings.HasSuffix(name, "(free)") ||
		strings.HasPrefix(name, "free/") ||
		strings.HasPrefix(name, "free-") ||
		strings.HasPrefix(name, "free:")
}

// cherryDisplayName strips the provider prefix for the upstream display name.
func cherryDisplayName(id string) string {
	if idx := strings.Index(id, ":"); idx >= 0 {
		return strings.TrimSpace(id[idx+1:])
	}
	return id
}

func (p *Cherry) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	inner, resolved, err := p.resolve(acc)
	if err != nil {
		return err
	}
	return inner.ChatStream(ctx, resolved, req, emit)
}

// readCherryGateway reads the `feature.api_gateway.*` rows from Cherry
// Studio's preference table. The DB is copied first because the app keeps it
// open in WAL mode, which a plain read-only open can fail to see.
func readCherryGateway(dbPath string) (cherryGateway, error) {
	g := cherryGateway{Host: "127.0.0.1", Port: 23333}
	if dbPath == "" {
		return g, fmt.Errorf("%w: cannot locate Cherry Studio database; set db_path in config", ErrAuth)
	}
	if _, err := os.Stat(dbPath); err != nil {
		return g, fmt.Errorf("%w: cannot read Cherry Studio database (%s); launch Cherry Studio once first", ErrAuth, dbPath)
	}
	prefs, err := cherryPreferences(dbPath)
	if err != nil {
		return g, fmt.Errorf("%w: Cherry Studio settings unreadable: %v", ErrAuth, err)
	}
	if v, ok := prefs["feature.api_gateway.enabled"]; ok {
		g.Enabled = cherryBool(v)
	}
	if v, ok := prefs["feature.api_gateway.host"]; ok {
		if s := cherryString(v); s != "" {
			g.Host = s
		}
	}
	if v, ok := prefs["feature.api_gateway.port"]; ok {
		if n, ok := cherryInt(v); ok && n > 0 {
			g.Port = n
		}
	}
	if v, ok := prefs["feature.api_gateway.api_key"]; ok {
		g.Key = cherryString(v)
	}
	return g, nil
}

// cherryPreferences reads the gateway preference rows. It prefers a direct
// read-only connection so settings changes are seen immediately; if the driver
// cannot attach read-only (odd permissions or a WAL it refuses to open), it
// falls back to copying the database aside.
func cherryPreferences(dbPath string) (map[string]string, error) {
	if prefs, err := queryCherryPrefs("file:" + dbPath + "?mode=ro&_pragma=busy_timeout(3000)"); err == nil {
		return prefs, nil
	}

	tmp, err := os.CreateTemp("", "cherry-prefs-*.sqlite")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)

	if err := copyFile(dbPath, tmpName); err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := copyFile(dbPath+suffix, tmpName+suffix); err == nil {
			defer os.Remove(tmpName + suffix)
		}
	}
	return queryCherryPrefs("file:" + tmpName + "?mode=ro")
}

func queryCherryPrefs(dsn string) (map[string]string, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.Query(`select key, value from preference where key like 'feature.api_gateway.%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// cherryString decodes a preference value. Cherry Studio stores values as
// JSON, but a hand-edited row may be a bare string.
func cherryString(raw string) string {
	var s string
	if json.Unmarshal([]byte(raw), &s) == nil {
		return s
	}
	return strings.Trim(strings.TrimSpace(raw), `"`)
}

func cherryBool(raw string) bool {
	var b bool
	if json.Unmarshal([]byte(raw), &b) == nil {
		return b
	}
	return strings.EqualFold(strings.Trim(strings.TrimSpace(raw), `"`), "true")
}

func cherryInt(raw string) (int, bool) {
	var n int
	if json.Unmarshal([]byte(raw), &n) == nil {
		return n, true
	}
	n, err := strconv.Atoi(strings.Trim(strings.TrimSpace(raw), `"`))
	return n, err == nil
}
