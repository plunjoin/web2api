// Command recaptcha-diag 诊断 Flow 打码页能否出现 grecaptcha.enterprise。
// 凭据只在进程内使用：不打印 Cookie / 邮箱 / HTML 原文。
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
	"web2api/internal/engine/flow/cdp"
)

func main() {
	dbPath := getenv("WEB2API_DB_PATH", "/app/data/web2api.db")
	outDir := getenv("DIAG_OUT", "/tmp/diag2")
	_ = os.MkdirAll(outDir, 0o755)

	cookies, label, err := loadCookies(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取账号失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("account=%s cookies=%d\n", label, len(cookies))
	summarizeCookies(cookies)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	browser, err := cdp.Launch(ctx, cdp.LaunchOptions{
		Binary:   strings.TrimSpace(os.Getenv("WEB2API_FLOW_BROWSER")),
		Headless: true,
		Timeout:  40 * time.Second,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动浏览器失败: %v\n", err)
		os.Exit(1)
	}
	defer browser.Close()

	browserContextID, err := browser.NewContext(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "创建上下文失败: %v\n", err)
		os.Exit(1)
	}
	page, err := browser.NewPage(ctx, browserContextID, "about:blank")
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开页面失败: %v\n", err)
		os.Exit(1)
	}
	if err := page.SetCookies(ctx, browserContextID, toCDP(cookies)); err != nil {
		fmt.Fprintf(os.Stderr, "注入 Cookie 失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("cookies_injected=ok")

	if err := page.Navigate(ctx, "https://flow.google.com/projects", 45*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "导航失败: %v\n", err)
		os.Exit(1)
	}
	time.Sleep(4 * time.Second)
	report(ctx, page, outDir, "after_warmup")

	siteKey := "6LdsFiUsAAAAAIjVDZcuLhaHiDn5nnHVXVRQGeMV"
	for _, host := range []string{"https://www.google.com", "https://www.recaptcha.net"} {
		url := host + "/recaptcha/enterprise.js?render=" + siteKey + "&trustedtypes=true"
		payload, _ := json.Marshal(map[string]any{"url": url, "timeoutMs": 15000})
		script := strings.TrimSpace(injectScript) + "(" + string(payload) + ")"
		val, err := page.Evaluate(ctx, script, true)
		if err != nil {
			fmt.Printf("inject host=%s err=%v\n", host, err)
			continue
		}
		fmt.Printf("inject host=%s result=%s\n", host, sanitize(val))
		break
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ready(ctx, page) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	report(ctx, page, outDir, "after_inject")
}

func report(ctx context.Context, page *cdp.Page, outDir, tag string) {
	href, _ := page.Evaluate(ctx, "location.href", false)
	title, _ := page.Evaluate(ctx, "document.title", false)
	readyState, _ := page.Evaluate(ctx, "document.readyState", false)
	bodyLen, _ := page.Evaluate(ctx, "String((document.body && document.body.innerText || '').length)", false)
	enterprise, _ := page.Evaluate(ctx, `JSON.stringify({
		grecaptcha: typeof grecaptcha,
		enterprise: (typeof grecaptcha !== 'undefined' && typeof grecaptcha.enterprise),
		execute: (typeof grecaptcha !== 'undefined' && grecaptcha.enterprise && typeof grecaptcha.enterprise.execute)
	})`, false)
	fmt.Printf("[%s] href=%s title=%s readyState=%s bodyChars=%s enterprise=%s\n",
		tag, sanitize(href), sanitize(title), sanitize(readyState), sanitize(bodyLen), sanitize(enterprise))
	if shot, err := page.Screenshot(ctx); err != nil {
		fmt.Printf("[%s] screenshot_err=%v\n", tag, err)
	} else {
		path := outDir + "/" + tag + ".png"
		if err := os.WriteFile(path, shot, 0o644); err != nil {
			fmt.Printf("[%s] screenshot_write_err=%v\n", tag, err)
		} else {
			fmt.Printf("[%s] screenshot=%s bytes=%d\n", tag, path, len(shot))
		}
	}
}

func ready(ctx context.Context, page *cdp.Page) bool {
	value, err := page.Evaluate(ctx, `(typeof grecaptcha !== 'undefined' && typeof grecaptcha.enterprise !== 'undefined' && typeof grecaptcha.enterprise.execute === 'function')`, false)
	return err == nil && strings.TrimSpace(value) == "true"
}

func loadCookies(dbPath string) ([]flow.Cookie, string, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", strings.ReplaceAll(dbPath, "\\", "/"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, "", err
	}
	defer db.Close()
	var id int64
	var label, raw string
	if err := db.QueryRow(`SELECT id, label, credentials FROM accounts WHERE engine='flow' AND enabled=1 ORDER BY id LIMIT 1`).Scan(&id, &label, &raw); err != nil {
		return nil, "", err
	}
	var creds flow.Credentials
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		return nil, "", err
	}
	cookies, err := flow.ParseCookies(creds.Cookies)
	if err != nil {
		return nil, "", err
	}
	return cookies, fmt.Sprintf("%s(#%d)", label, id), nil
}

func summarizeCookies(cookies []flow.Cookie) {
	byDomain := map[string]int{}
	names := map[string]bool{}
	for _, cookie := range cookies {
		domain := cookie.Domain
		if domain == "" {
			domain = "(no-domain)"
		}
		byDomain[domain]++
		names[cookie.Name] = true
	}
	fmt.Printf("domains=%v\n", byDomain)
	for _, name := range []string{"OSID", "__Secure-OSID", "SID", "HSID", "SSID", "APISID", "SAPISID", "__Secure-1PSID", "__Secure-3PSID"} {
		fmt.Printf("has_%s=%v\n", name, names[name])
	}
}

func toCDP(cookies []flow.Cookie) []cdp.Cookie {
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
		if cookie.Path == "" {
			item.Path = "/"
		}
		if cookie.SameSite == "" {
			item.SameSite = "Lax"
		}
		if item.Domain == "" {
			item.URL = "https://flow.google.com/"
		}
		out = append(out, item)
	}
	return out
}

func sanitize(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "\n", " ")
	if len(value) > 300 {
		return value[:300] + "…"
	}
	return value
}

func getenv(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

const injectScript = `
(({url, timeoutMs}) => new Promise((resolve, reject) => {
    const script = document.createElement('script');
    const nonceSource = Array.from(document.scripts).find(node => node.nonce);
    if (nonceSource) script.nonce = nonceSource.nonce;
    script.async = true;
    let settled = false;
    const finish = (error) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        script.onload = null;
        script.onerror = null;
        if (error) { script.remove(); reject(error); }
        else { resolve(true); }
    };
    const timer = setTimeout(() => { finish(new Error('reCAPTCHA script load timeout')); }, timeoutMs);
    script.onload = () => finish();
    script.onerror = () => finish(new Error('reCAPTCHA script failed to load'));
    try {
        try { script.src = url; }
        catch (error) {
            const policyKey = '__web2apiRecaptchaScriptURLPolicy';
            if (!window[policyKey]) {
                window[policyKey] = window.trustedTypes.createPolicy(
                    'web2api-recaptcha', {createScriptURL: value => value});
            }
            script.src = window[policyKey].createScriptURL(url);
        }
        (document.head || document.documentElement).appendChild(script);
    } catch (error) { finish(error); }
}))
`
