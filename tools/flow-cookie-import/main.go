// Command flow-cookie-import replaces cookies on a single Flow account.
// It never prints cookie values, tokens, or emails.
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"web2api/internal/engine/flow"
)

func main() {
	dbPath := getenv("WEB2API_DB_PATH", "/opt/web2api/data/web2api.db")
	cookieFile := getenv("COOKIE_FILE", "")
	backupDir := getenv("BACKUP_DIR", "/opt/web2api/data/credential-backups")
	if cookieFile == "" {
		fatal("COOKIE_FILE is required")
	}
	wantID := int64(0)
	if raw := strings.TrimSpace(os.Getenv("ACCOUNT_ID")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			fatal("invalid ACCOUNT_ID")
		}
		wantID = id
	}

	cookies, err := loadCookies(cookieFile)
	if err != nil {
		fatal("load cookies: %v", err)
	}
	encoded, err := json.Marshal(cookies)
	if err != nil {
		fatal("marshal cookies: %v", err)
	}
	if err := (flow.Credentials{Cookies: string(encoded)}).Validate(); err != nil {
		fatal("validate cookies: %v", err)
	}
	fmt.Printf("incoming_cookie_count=%d validate=ok\n", len(cookies))

	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(8000)", strings.ReplaceAll(dbPath, "\\", "/"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		fatal("open db: %v", err)
	}
	defer db.Close()

	id, raw, err := selectAccount(db, wantID)
	if err != nil {
		fatal("select account: %v", err)
	}
	var creds flow.Credentials
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		fatal("parse existing credentials: %v", err)
	}
	oldCount := 0
	if existing, err := flow.ParseCookies(creds.Cookies); err == nil {
		oldCount = len(existing)
	}
	fmt.Printf("target_account_id=%d existing_cookie_count=%d email_kept=%v project_id_kept=%v\n",
		id, oldCount, strings.TrimSpace(creds.Email) != "", strings.TrimSpace(creds.ProjectID) != "")

	if err := backupCredentials(backupDir, id, raw); err != nil {
		fatal("backup: %v", err)
	}

	expected := creds.Cookies
	creds.Cookies = string(encoded)
	next, err := json.Marshal(creds)
	if err != nil {
		fatal("marshal credentials: %v", err)
	}
	res, err := db.Exec(`UPDATE accounts SET credentials = ?, updated_at = strftime('%s','now')
		WHERE id = ? AND engine = 'flow' AND coalesce(json_extract(credentials, '$.cookies'), '') = ?`,
		string(next), id, expected)
	if err != nil {
		fatal("update: %v", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		fatal("update wrote 0 rows (cookies changed concurrently or account mismatch)")
	}
	fmt.Printf("result=OK wrote=true account_id=%d new_cookie_count=%d\n", id, len(cookies))
}

func selectAccount(db *sql.DB, wantID int64) (int64, string, error) {
	if wantID > 0 {
		var engine, raw string
		if err := db.QueryRow(`SELECT engine, credentials FROM accounts WHERE id = ?`, wantID).Scan(&engine, &raw); err != nil {
			return 0, "", err
		}
		if engine != "flow" {
			return 0, "", fmt.Errorf("account %d is not a flow account", wantID)
		}
		return wantID, raw, nil
	}
	rows, err := db.Query(`SELECT id, credentials FROM accounts WHERE engine='flow' AND enabled=1 ORDER BY id`)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	type row struct {
		id  int64
		raw string
	}
	var found []row
	for rows.Next() {
		var item row
		if err := rows.Scan(&item.id, &item.raw); err != nil {
			return 0, "", err
		}
		found = append(found, item)
	}
	if len(found) == 0 {
		return 0, "", fmt.Errorf("no enabled flow account")
	}
	if len(found) > 1 {
		return 0, "", fmt.Errorf("refusing to guess: %d enabled flow accounts; set ACCOUNT_ID", len(found))
	}
	return found[0].id, found[0].raw, nil
}

func loadCookies(path string) ([]flow.Cookie, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cookies []flow.Cookie
	if err := json.Unmarshal(data, &cookies); err != nil {
		return nil, err
	}
	if len(cookies) == 0 {
		return nil, fmt.Errorf("cookie file is empty")
	}
	return cookies, nil
}

func backupCredentials(dir string, id int64, raw string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	name := fmt.Sprintf("account-%d-pre-import-%s.json", id, time.Now().UTC().Format("20060102-150405"))
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		return err
	}
	fmt.Printf("backup=ok path_basename=%s bytes=%d\n", name, len(raw))
	return nil
}

func getenv(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "result=ERROR "+format+"\n", args...)
	os.Exit(1)
}
