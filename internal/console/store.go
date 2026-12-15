package console

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Use a single writer. Settings, deployment snapshots, and chats can be
// replaced atomically without exposing half-written JSON to the web UI.
type Store struct {
	db *sql.DB
}

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "console.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	file.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		PRAGMA busy_timeout=5000;
		PRAGMA journal_mode=WAL;
		CREATE TABLE IF NOT EXISTS documents(
		  kind TEXT, id TEXT, data TEXT NOT NULL, updated INTEGER,
		  PRIMARY KEY(kind,id)
		);
		CREATE TABLE IF NOT EXISTS api_keys(
		  id TEXT PRIMARY KEY, label TEXT NOT NULL, digest BLOB UNIQUE NOT NULL,
		  scope TEXT NOT NULL, expires INTEGER NOT NULL, created INTEGER NOT NULL,
		  requests INTEGER NOT NULL DEFAULT 0, last_used INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS daily(
		  day TEXT, account TEXT, cu REAL DEFAULT 0, requests INTEGER DEFAULT 0,
		  prompt INTEGER DEFAULT 0, completion INTEGER DEFAULT 0,
		  PRIMARY KEY(day,account)
		);
		CREATE TABLE IF NOT EXISTS balances(account TEXT PRIMARY KEY, balance REAL, fetched TEXT);
		CREATE TABLE IF NOT EXISTS deployments(
		  id TEXT PRIMARY KEY, model TEXT, gpu TEXT, state TEXT, started INTEGER,
		  load_ms INTEGER DEFAULT 0, vram INTEGER DEFAULT 0, cu REAL DEFAULT 0,
		  message TEXT, logs TEXT, tokens INTEGER DEFAULT 0, duration_ms INTEGER DEFAULT 0,
		  images INTEGER DEFAULT 0, image_ms INTEGER DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS notices(
		  id INTEGER PRIMARY KEY, created INTEGER NOT NULL, message TEXT NOT NULL
		);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

var validID = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

func ValidID(id string) bool {
	return validID.MatchString(id) && id != "." && id != ".."
}

func (s *Store) Put(kind, id string, v any) error {
	if !ValidID(id) {
		return errors.New("无效的记录标识")
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR REPLACE INTO documents VALUES(?,?,?,?)`, kind, id, string(data), time.Now().UnixMilli())
	return err
}

func (s *Store) Get(kind, id string, dst any) error {
	var data []byte
	if err := s.db.QueryRow("SELECT data FROM documents WHERE kind=? AND id=?", kind, id).Scan(&data); err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func (s *Store) List(kind string) ([]json.RawMessage, error) {
	rows, err := s.db.Query("SELECT data FROM documents WHERE kind=? ORDER BY updated DESC", kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]json.RawMessage, 0)
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		out = append(out, data)
	}
	return out, rows.Err()
}

func (s *Store) Delete(kind, id string) error {
	_, err := s.db.Exec("DELETE FROM documents WHERE kind=? AND id=?", kind, id)
	return err
}

type Key struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Scope    string `json:"scope"`
	Expires  int64  `json:"expires"`
	Created  int64  `json:"created"`
	LastUsed int64  `json:"lastUsed"`
	Requests int64  `json:"requests"`
}

func (s *Store) Issue(k Key) (string, error) {
	k.Label = strings.TrimSpace(k.Label)
	if k.Label == "" || len(k.Label) > 120 {
		return "", errors.New("请输入有效的密钥名称")
	}
	switch k.Scope {
	case "all", "chat", "images", "console:read", "console:manage":
	default:
		return "", errors.New("请选择有效的密钥权限")
	}
	now := time.Now().Unix()
	if k.Expires != 0 && k.Expires <= now {
		return "", errors.New("有效期必须晚于当前时间")
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	raw := "cc-" + hex.EncodeToString(random)
	digest := sha256.Sum256([]byte(raw))
	_, err := s.db.Exec("INSERT INTO api_keys(id,label,digest,scope,expires,created) VALUES(?,?,?,?,?,?)",
		raw[:13], k.Label, digest[:], k.Scope, k.Expires, now)
	if err != nil {
		return "", err
	}
	return raw, nil
}

func (s *Store) Authorize(raw, scope string) (string, error) {
	hash := sha256.Sum256([]byte(raw))
	now := time.Now().Unix()
	var id string
	// "all" has always meant all inference endpoints. Keep both key families
	// separate, including for keys issued before the console API existed.
	err := s.db.QueryRow(`UPDATE api_keys SET requests=requests+1, last_used=?1
		WHERE digest=?2 AND (expires=0 OR expires>?1) AND (
		  (scope IN ('all', 'chat', 'images') AND ?3='models') OR
		  (scope IN ('all', ?3) AND ?3 IN ('chat', 'images')) OR
		  (scope IN ('console:manage', ?3) AND ?3 IN ('console:read', 'console:manage'))
		) RETURNING id`, now, hash[:], scope).Scan(&id)
	return id, err
}

func (s *Store) Revoke(id string) error {
	_, err := s.db.Exec("DELETE FROM api_keys WHERE id=?", id)
	return err
}

func (s *Store) Keys() ([]Key, error) {
	rows, err := s.db.Query("SELECT id,label,scope,expires,created,last_used,requests FROM api_keys ORDER BY created DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Key, 0)
	for rows.Next() {
		var k Key
		if err := rows.Scan(&k.ID, &k.Label, &k.Scope, &k.Expires, &k.Created, &k.LastUsed, &k.Requests); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) RecordBalance(account, fetched string, balance float64) error {
	if fetched == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var prev float64
	var last string
	err = tx.QueryRow(`SELECT balance,fetched FROM balances WHERE account=?`, account).Scan(&prev, &last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if last == fetched {
		return nil
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO balances VALUES(?,?,?)`, account, balance, fetched); err != nil {
		return err
	}
	if prev > balance && last != "" {
		_, err = tx.Exec(`INSERT INTO daily(day,account,cu) VALUES(date('now','localtime'),?,?)
			ON CONFLICT(day,account) DO UPDATE SET cu=cu+excluded.cu`, account, prev-balance)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Usage(account, run string, prompt, generated int64, elapsed time.Duration, images int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO daily(day,account,requests,prompt,completion)
		VALUES(date('now','localtime'),?,1,?,?) ON CONFLICT(day,account) DO UPDATE SET
		requests=requests+1,prompt=prompt+excluded.prompt,completion=completion+excluded.completion`,
		account, prompt, generated)
	if err != nil {
		return err
	}
	if images > 0 {
		_, err = tx.Exec("UPDATE deployments SET images=images+?,image_ms=image_ms+? WHERE id=?", images, elapsed.Milliseconds(), run)
	} else if generated > 0 {
		_, err = tx.Exec("UPDATE deployments SET tokens=tokens+?,duration_ms=duration_ms+? WHERE id=?", generated, elapsed.Milliseconds(), run)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

type Deployment struct {
	ID, Model, GPU, State, Message, Logs string
	Started, LoadMS                      int64
	VRAM                                 int
	CU                                   float64
}

func (s *Store) Record(d Deployment) error {
	_, err := s.db.Exec(`INSERT INTO deployments(id,model,gpu,state,started,load_ms,vram,cu,message,logs)
		VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET
		model=excluded.model,state=excluded.state,gpu=coalesce(nullif(excluded.gpu,''),gpu),
		vram=max(vram,excluded.vram),cu=max(cu,excluded.cu),message=excluded.message,
		logs=excluded.logs,load_ms=CASE WHEN load_ms=0 THEN excluded.load_ms ELSE load_ms END`,
		d.ID, d.Model, d.GPU, d.State, d.Started, d.LoadMS, d.VRAM, d.CU, d.Message, d.Logs)
	return err
}

func (s *Store) Notify(message string) error {
	_, err := s.db.Exec(`INSERT INTO notices(created,message) VALUES(unixepoch(),?)`, message)
	return err
}

func (s *Store) Prune() error {
	_, err := s.db.Exec(`UPDATE deployments SET logs='',message='' WHERE started<unixepoch('-30 days') AND (logs<>'' OR message<>'');
		DELETE FROM notices WHERE created<unixepoch('-30 days');
		DELETE FROM documents WHERE kind='run' AND updated<unixepoch('-30 days')*1000;`)
	return err
}

func (s *Store) Stats() (map[string]any, error) {
	result := make(map[string]any)
	for name, query := range map[string]string{
		"daily": `SELECT day, sum(cu) cu,sum(requests) requests,sum(prompt) prompt,sum(completion) completion
			FROM daily GROUP BY day ORDER BY day DESC LIMIT 90`,
		"deployments": `SELECT id,model,gpu,state,started,load_ms loadMs,vram,cu,message,
			round(1000.0*tokens/nullif(duration_ms,0),1) tps,round(image_ms/1000.0/nullif(images,0),2) imageSeconds
			FROM deployments ORDER BY started DESC LIMIT 100`,
		"notices": `SELECT id,created,message FROM notices ORDER BY id DESC LIMIT 80`,
	} {
		rows, err := s.db.Query(query)
		if err != nil {
			return nil, err
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			return nil, err
		}
		items := make([]map[string]any, 0)
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range cols {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return nil, err
			}
			item := make(map[string]any)
			for i, key := range cols {
				item[key] = values[i]
			}
			items = append(items, item)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		result[name] = items
	}
	return result, nil
}

func (s *Store) Logs(id string) (string, error) {
	var logs string
	err := s.db.QueryRow("SELECT logs FROM deployments WHERE id=?", id).Scan(&logs)
	return logs, err
}
