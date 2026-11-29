// Command token-diag 采集一次 Flow reCAPTCHA token 并只报告成败与长度。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"web2api/internal/engine/flow"
)

func main() {
	dbPath := getenv("WEB2API_DB_PATH", "/app/data/web2api.db")
	cookies, label, projectID, err := loadAccount(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取账号失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("account=%s cookies=%d project_id_set=%v\n", label, len(cookies), strings.TrimSpace(projectID) != "")

	provider := flow.NewBrowserCaptchaProvider()
	provider.Binary = strings.TrimSpace(os.Getenv("WEB2API_FLOW_BROWSER"))
	provider.Headless = true
	defer provider.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	started := time.Now()
	result, err := provider.Token(ctx, projectID, flowAction(), cookies, "")
	elapsed := time.Since(started).Truncate(time.Millisecond)
	if err != nil {
		fmt.Printf("token=FAIL elapsed=%s err=%v\n", elapsed, err)
		os.Exit(2)
	}
	token := strings.TrimSpace(result.Token)
	fmt.Printf("token=OK elapsed=%s length=%d ua_len=%d lang=%s\n", elapsed, len(token), len(result.UserAgent), result.AcceptLanguage)
}

func flowAction() string {
	if action := strings.TrimSpace(os.Getenv("FLOW_CAPTCHA_ACTION")); action != "" {
		return action
	}
	return "IMAGE_GENERATION"
}

func loadAccount(dbPath string) ([]flow.Cookie, string, string, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", strings.ReplaceAll(dbPath, "\\", "/"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, "", "", err
	}
	defer db.Close()
	var id int64
	var label, raw string
	if err := db.QueryRow(`SELECT id, label, credentials FROM accounts WHERE engine='flow' AND enabled=1 ORDER BY id LIMIT 1`).Scan(&id, &label, &raw); err != nil {
		return nil, "", "", err
	}
	var creds flow.Credentials
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		return nil, "", "", err
	}
	cookies, err := flow.ParseCookies(creds.Cookies)
	if err != nil {
		return nil, "", "", err
	}
	return cookies, fmt.Sprintf("%s(#%d)", label, id), creds.ProjectID, nil
}

func getenv(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
