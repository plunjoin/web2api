// Command flow-cookie-refresh uses the deployed Flow Chromium to visit
// flow.google.com with the stored session, then writes refreshed cookies
// back only if the project page still shows a login email.
//
// This is a manual CLI. Production keep-alive is the in-process ticker
// started with the service (engines.flow.refresh_seconds, default 25m).
//
// It never prints cookie values, tokens, or emails.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"web2api/internal/engine/flow"
	"web2api/internal/engine/flow/cdp"
)

func main() {
	dbPath := getenv("WEB2API_DB_PATH", "/app/data/web2api.db")
	writeBack := os.Getenv("FLOW_COOKIE_WRITE") != "0"
	account, err := loadAccount(dbPath)
	if err != nil {
		fatal("load account: %v", err)
	}
	fmt.Printf("account_id=%d cookie_count=%d project_id_set=%v email_set=%v\n",
		account.id, len(account.cookies), strings.TrimSpace(account.creds.ProjectID) != "", strings.TrimSpace(account.creds.Email) != "")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	binary := strings.TrimSpace(os.Getenv("WEB2API_FLOW_BROWSER"))
	browser, err := cdp.Launch(ctx, cdp.LaunchOptions{
		Binary:   binary,
		Headless: true,
		Timeout:  40 * time.Second,
	})
	if err != nil {
		fatal("launch browser: %v", err)
	}
	defer browser.Close()
	fmt.Printf("browser=ok binary_set=%v\n", binary != "")

	browserContextID, err := browser.NewContext(ctx)
	if err != nil {
		fatal("new context: %v", err)
	}
	defer browser.DisposeContext(context.WithoutCancel(ctx), browserContextID)

	page, err := browser.NewPage(ctx, browserContextID, "about:blank")
	if err != nil {
		fatal("new page: %v", err)
	}
	defer page.Close(context.WithoutCancel(ctx))

	if err := page.SetCookies(ctx, browserContextID, toCDPCookies(account.cookies)); err != nil {
		fatal("inject cookies: %v", err)
	}
	fmt.Printf("cookies_injected=%d\n", len(account.cookies))

	targets := []string{"https://flow.google.com/projects"}
	if pid := strings.TrimSpace(account.creds.ProjectID); pid != "" {
		targets = []string{
			"https://flow.google.com/project/" + pid,
			"https://flow.google.com/projects",
		}
	}

	var loaded string
	var navErr error
	for _, target := range targets {
		if err := page.Navigate(ctx, target, 45*time.Second); err != nil {
			navErr = err
			continue
		}
		loaded = target
		break
	}
	if loaded == "" {
		fatal("navigate failed: %v", navErr)
	}
	fmt.Printf("navigated_target_host=flow.google.com path=%s\n", sanitizePath(loaded))

	var snap pageSnapshot
	deadline := time.Now().Add(35 * time.Second)
	for {
		snap, err = inspectPage(ctx, page)
		if err != nil {
			fatal("inspect page: %v", err)
		}
		if snap.NeedsHuman || snap.HasLoginEmail {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			fatal("timeout while waiting for page: %v", ctx.Err())
		case <-time.After(1500 * time.Millisecond):
		}
	}

	fmt.Printf("final_host=%s final_path=%s title=%s ready=%s has_login_email=%v needs_human=%v signals=%s headings=%s signin_cta=%s\n",
		snap.Host, snap.Path, sanitizeText(snap.Title), snap.Ready, snap.HasLoginEmail, snap.NeedsHuman, snap.SignalSummary(), sanitizeText(strings.Join(snap.Headings, " | ")), snap.SignInCTA)

	if snap.NeedsHuman {
		fmt.Printf("result=NEED_LOGIN reason=%s\n", snap.HumanReason)
		os.Exit(3)
	}
	if !snap.HasLoginEmail {
		fmt.Printf("result=NO_EMAIL host=%s path=%s\n", snap.Host, snap.Path)
		os.Exit(4)
	}
	if !strings.EqualFold(snap.Host, "flow.google.com") {
		fmt.Printf("result=UNEXPECTED_HOST host=%s path=%s\n", snap.Host, snap.Path)
		os.Exit(5)
	}

	exported, err := getCookies(ctx, browser, browserContextID)
	if err != nil {
		fatal("export cookies: %v", err)
	}
	fmt.Printf("exported_cookie_count=%d\n", len(exported))
	if err := (flow.Credentials{}).Validate(); err == nil {
		// keep compiler happy if Validate signature used differently
	}
	if err := (flow.Credentials{Cookies: mustJSON(exported)}).Validate(); err != nil {
		fmt.Printf("result=INVALID_EXPORTED err=%v\n", err)
		os.Exit(6)
	}

	if !writeBack {
		fmt.Printf("result=OK_DRY_RUN wrote=false\n")
		return
	}

	next := account.creds
	next.Cookies = mustJSON(exported)
	if extracted := strings.TrimSpace(snap.Email); extracted != "" {
		next.Email = extracted
	}
	raw, err := json.Marshal(next)
	if err != nil {
		fatal("marshal credentials: %v", err)
	}
	wrote, err := writeCredentials(dbPath, account.id, account.creds.Cookies, string(raw))
	if err != nil {
		fatal("write credentials: %v", err)
	}
	fmt.Printf("result=OK wrote=%v cookie_count=%d\n", wrote, len(exported))
}

type accountRow struct {
	id      int64
	creds   flow.Credentials
	cookies []flow.Cookie
}

func loadAccount(dbPath string) (accountRow, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)", strings.ReplaceAll(dbPath, "\\", "/"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return accountRow{}, err
	}
	defer db.Close()
	var id int64
	var raw string
	if err := db.QueryRow(`SELECT id, credentials FROM accounts WHERE engine='flow' AND enabled=1 ORDER BY id LIMIT 1`).Scan(&id, &raw); err != nil {
		return accountRow{}, err
	}
	var creds flow.Credentials
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		return accountRow{}, err
	}
	cookies, err := flow.ParseCookies(creds.Cookies)
	if err != nil {
		return accountRow{}, err
	}
	return accountRow{id: id, creds: creds, cookies: cookies}, nil
}

func writeCredentials(dbPath string, id int64, expectedCookies, credentials string) (bool, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(8000)", strings.ReplaceAll(dbPath, "\\", "/"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return false, err
	}
	defer db.Close()
	res, err := db.Exec(`UPDATE accounts SET credentials = ?, updated_at = strftime('%s','now')
		WHERE id = ? AND coalesce(json_extract(credentials, '$.cookies'), '') = ?`,
		credentials, id, expectedCookies)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func toCDPCookies(cookies []flow.Cookie) []cdp.Cookie {
	out := make([]cdp.Cookie, 0, len(cookies))
	for _, cookie := range cookies {
		item := cdp.Cookie{
			Name:     cookie.Name,
			Value:    cookie.Value,
			Domain:   cookie.Domain,
			Path:     cookie.Path,
			Secure:   cookie.Secure,
			HTTPOnly: cookie.HTTPOnly,
			SameSite: cookie.SameSite,
			Expires:  cookie.Expires,
		}
		if item.Path == "" {
			item.Path = "/"
		}
		if item.SameSite == "" {
			item.SameSite = "Lax"
		}
		if item.Domain == "" {
			item.URL = "https://flow.google.com/"
		}
		out = append(out, item)
	}
	return out
}

func getCookies(ctx context.Context, browser *cdp.Browser, browserContextID string) ([]flow.Cookie, error) {
	params := map[string]any{}
	if browserContextID != "" {
		params["browserContextId"] = browserContextID
	}
	raw, err := browser.Conn().Call(ctx, "Storage.getCookies", params, "")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Cookies []flow.Cookie `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	// Drop CDP-only URL field so stored cookies stay domain+path scoped.
	for i := range payload.Cookies {
		payload.Cookies[i].URL = ""
	}
	return payload.Cookies, nil
}

type pageSnapshot struct {
	Host         string          `json:"host"`
	Path         string          `json:"path"`
	Title        string          `json:"title"`
	Ready        string          `json:"ready"`
	HasLoginEmail bool           `json:"has_login_email"`
	Email        string          `json:"email"`
	NeedsHuman   bool            `json:"needs_human"`
	HumanReason  string          `json:"human_reason"`
	Signals      map[string]bool `json:"signals"`
	Headings     []string        `json:"headings"`
	SignInCTA    string          `json:"signin_cta"`
}

func (s pageSnapshot) SignalSummary() string {
	var parts []string
	for _, name := range []string{"identifier", "password", "totp", "captcha", "consent", "choose_account", "signin", "about", "signin_cta"} {
		if s.Signals[name] {
			parts = append(parts, name)
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

func inspectPage(ctx context.Context, page *cdp.Page) (pageSnapshot, error) {
	const script = `(() => {
  const u = new URL(location.href);
  const html = document.documentElement ? document.documentElement.innerHTML : "";
  const emailMatch = html.match(/"oPEP7c"\s*:\s*"([^"]*)"/);
  const email = emailMatch && emailMatch[1] ? emailMatch[1] : "";
  const path = u.pathname || "";
  const host = u.host || "";
  const headings = Array.from(document.querySelectorAll('h1,h2')).map(el => (el.innerText||'').trim()).filter(Boolean).slice(0,4);
  const links = Array.from(document.querySelectorAll('a,button')).map(el => ((el.innerText||el.getAttribute('aria-label')||'')).trim()).filter(Boolean);
  const signinText = links.find(t => /sign in|log in|登录|登入/i.test(t)) || "";
  const signals = {
    identifier: !!document.querySelector('#identifierId, input[type="email"][name="identifier"], input[name="identifier"]'),
    password: !!document.querySelector('input[type="password"], input[name="Passwd"], #password'),
    totp: /\/signin\/challenge|totp|TotpPin|idvPreregisteredPhone|challenge\//i.test(path + u.href) || !!document.querySelector('#totpPin, input[name="totpPin"]'),
    captcha: /captcha/i.test(path) || !!document.querySelector('#captchaimg, iframe[src*="recaptcha"]'),
    consent: /consent\.google\.com/i.test(host) || /\/signin\/oauth/i.test(path),
    choose_account: !!document.querySelector('[data-identifier], #choose-account-0, form[action*="AccountChooser"]'),
    signin: /accounts\.google\.com/i.test(host) || /\/signin\b/i.test(path),
    about: path === "/about" || path === "/about/",
    signin_cta: !!signinText
  };
  let reason = "";
  if (signals.totp) reason = "2fa_or_challenge";
  else if (signals.password) reason = "password";
  else if (signals.identifier || signals.choose_account || signals.signin) reason = "google_login";
  else if (signals.consent) reason = "consent";
  else if (signals.captcha) reason = "captcha";
  const needs = reason !== "" && !email;
  return JSON.stringify({
    host, path, title: document.title || "", ready: document.readyState,
    has_login_email: email !== "", email, needs_human: needs, human_reason: reason, signals,
    headings, signin_cta: signinText ? "present" : ""
  });
})()`
	raw, err := page.Evaluate(ctx, script, false)
	if err != nil {
		return pageSnapshot{}, err
	}
	var snap pageSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return pageSnapshot{}, fmt.Errorf("parse snapshot: %w raw_len=%d", err, len(raw))
	}
	// Keep email only in-process for optional credential update.
	snap.Title = sanitizeText(snap.Title)
	snap.Path = sanitizePath("https://" + snap.Host + snap.Path)
	return snap, nil
}

var emailPattern = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

func sanitizeText(s string) string {
	s = emailPattern.ReplaceAllString(s, "<email>")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	if s == "" {
		return "(empty)"
	}
	return s
}

func sanitizePath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable)"
	}
	return u.Path
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		fatal("json: %v", err)
	}
	return string(data)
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
