// Package googlecache keeps a copy of a Google account's mail, contacts and Drive file list in the personal cloud's Postgres
// (safe-phone/infra/oracle, postgres/cache.sql) and queries it. It only ever reads from Google.
package googlecache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Key is a machine key of the personal cloud.
type Key struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

const (
	syncKey   = "/cloud/machines/google-cache-sync"
	readerKey = "/cloud/machines/google-cache-reader"
)

// loadKey reads a key from personal-secrets. A host without that store names a private file holding the
// same record in GOOGLE_CACHE_KEY_FILE.
func loadKey(ctx context.Context, record string) (Key, error) {
	path := os.Getenv("GOOGLE_CACHE_KEY_FILE")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Key{}, err
		}
		helper := os.Getenv("PERSONAL_SECRETS")
		if helper == "" {
			helper = filepath.Join(home, "repos/skamensky/personal-gcp/scripts/personal-secrets.py")
		}
		private, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "google-cache-")
		if err != nil {
			return Key{}, err
		}
		defer os.RemoveAll(private)
		path = filepath.Join(private, "key.json")
		var problem bytes.Buffer
		helperRun := exec.CommandContext(ctx, "python3", helper, "get", record, "--output", path)
		helperRun.Stderr = &problem
		if err := helperRun.Run(); err != nil {
			return Key{}, fmt.Errorf("read %s from personal-secrets: %w: %.300s", record, err, problem.String())
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Key{}, err
	}
	var key Key
	if err := json.Unmarshal(data, &key); err != nil || key.URL == "" || key.Token == "" {
		return Key{}, fmt.Errorf("%s is not a machine key record", record)
	}
	return key, nil
}

// cloudError is an answer from the personal cloud other than success. It leaves out the details Postgres
// adds, which can quote a value.
type cloudError struct {
	Status  int
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *cloudError) Error() string {
	return fmt.Sprintf("personal cloud answered %d %s: %.300s", e.Status, e.Code, e.Message)
}

type cloud struct {
	key  Key
	http *http.Client
}

func newCloud(key Key) *cloud { return &cloud{key, &http.Client{Timeout: 2 * time.Minute}} }

func (c *cloud) post(ctx context.Context, path string, body []byte) ([]byte, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.key.URL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+c.key.Token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Content-Profile", "cache")
	a, err := c.http.Do(r)
	if err != nil {
		return nil, err
	}
	defer a.Body.Close()
	out, err := io.ReadAll(a.Body)
	if err != nil {
		return nil, err
	}
	if a.StatusCode >= 300 {
		e := &cloudError{Status: a.StatusCode}
		_ = json.Unmarshal(out, e)
		return nil, e
	}
	return out, nil
}

// call runs one function of the cache schema. Each can safely run twice, so it retries.
func (c *cloud) call(ctx context.Context, function string, args map[string]any, out any) error {
	body, err := encode(args)
	if err != nil {
		return err
	}
	return retry(ctx, func() error {
		answer, err := c.post(ctx, "/rest/v1/rpc/"+function, body)
		if err != nil || out == nil {
			return err
		}
		return json.Unmarshal(answer, out)
	})
}

// encode writes JSON that Postgres can hold: without NUL, and without Go's escaping of HTML, which would
// make mail several times larger.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	in := bytes.TrimSpace(b.Bytes())
	if !bytes.Contains(in, []byte(`\u0000`)) {
		return in, nil
	}
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); i++ {
		if in[i] == '\\' {
			if bytes.HasPrefix(in[i:], []byte(`\u0000`)) {
				i += 5
				continue
			}
			out = append(out, in[i], in[i+1])
			i++
			continue
		}
		out = append(out, in[i])
	}
	return out, nil
}

// Query runs one SELECT over the cache and returns the server's JSON answer: rows, count, truncated, ms.
func Query(ctx context.Context, sql string, params []string, limit int) (json.RawMessage, error) {
	key, err := loadKey(ctx, readerKey)
	if err != nil {
		return nil, err
	}
	if params == nil {
		params = []string{}
	}
	body, err := encode(map[string]any{"sql": sql, "params": params, "limit": limit})
	if err != nil {
		return nil, err
	}
	return newCloud(key).post(ctx, "/functions/v1/cache/query", body)
}

// Status tells how fresh and how large the cache is.
func Status(ctx context.Context) (json.RawMessage, error) {
	answer, err := Query(ctx, `select account, source, synced_at, extract(epoch from now() - synced_at)::int as seconds_old,
		changed_at, reconciled_at, cursor is not null as complete, error, error_since,
		case source when 'gmail' then (select count(*) from gmail_messages m where m.account = s.account)
			when 'contacts' then (select count(*) from contacts c where c.account = s.account)
			else (select count(*) from drive_files f where f.account = s.account) end as records
		from syncs s order by account, source`, nil, 0)
	if err != nil {
		return nil, err
	}
	var out struct {
		Rows json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(answer, &out); err != nil {
		return nil, err
	}
	if len(out.Rows) == 0 {
		return nil, errors.New("personal cloud sent no rows")
	}
	return out.Rows, nil
}
