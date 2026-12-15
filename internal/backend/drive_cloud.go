package backend

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

const driveCallback = "/api/drive/cloud/callback"
const driveCookie = "cc-drive-login"

type driveLogin struct {
	state, browser, verifier, redirect, clientID string
	accountID, email                             string
	expires                                      time.Time
}

// Only these fields may come from a browser. The account email, code verifier
// and Google endpoints are always supplied by the server.
type cloudRequest struct {
	AccountID string          `json:"accountId"`
	Client    json.RawMessage `json:"client,omitempty"`
	Name      string          `json:"name"`
	Workflow  json.RawMessage `json:"workflow,omitempty"`
	Pinned    bool            `json:"pinned"`
	Days      int             `json:"days"`
	Selection []struct {
		Path    string `json:"path"`
		ID      string `json:"id"`
		Version string `json:"version"`
	} `json:"selection"`
	Model json.RawMessage `json:"model,omitempty"`
}

func (b *RealBackend) driveAccount(id string, activeOnly bool) (string, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.pendingAdd == nil && (!activeOnly || b.activeAccountID != nil && *b.activeAccountID == id) {
		for _, account := range b.accounts {
			if account.ID == id && account.Email != "" {
				return account.Email, nil
			}
		}
	}
	return "", errors.New("请在账号管理中选择 Google 账号，并刷新页面")
}

func (b *RealBackend) callDrive(action string, payload any) (map[string]any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := b.cli.RunAccountHelper("drive", []string{action}, string(data), &result); err != nil {
		return nil, errors.New("Drive 请求未完成，请刷新清单后重试")
	}
	if result["ok"] != true {
		failure, _ := result["error"].(map[string]any)
		if detail, ok := failure["detail"].(string); ok && failure["kind"] == "drive" && detail != "" {
			return nil, errors.New(detail)
		}
		return nil, errors.New("Drive 操作失败，请检查凭据和请求内容后刷新")
	}
	return result, nil
}

func driveRedirect(r *http.Request) string {
	scheme := "https"
	host := (&url.URL{Host: r.Host}).Hostname()
	if r.TLS == nil && (host == "localhost" || host == "127.0.0.1" || host == "::1") {
		scheme = "http"
	}
	return scheme + "://" + r.Host + driveCallback
}

func (b *RealBackend) cloudDrive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	action := strings.TrimPrefix(r.URL.Path, "/api/drive/cloud/")
	if action == "callback" && r.Method == http.MethodGet {
		b.finishDriveLogin(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "请使用 POST"})
		return
	}
	var req cloudRequest
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 3<<20)).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "请提交有效的 JSON"})
		return
	}
	b.driveMu.Lock()
	defer b.driveMu.Unlock()
	result, err := b.cloudAction(w, r, action, req)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, result)
}

func (b *RealBackend) cloudAction(w http.ResponseWriter, r *http.Request, action string, req cloudRequest) (map[string]any, error) {
	redirect := driveRedirect(r)
	if action == "configure" {
		if len(req.Client) == 0 || len(req.Client) > 32<<10 {
			return nil, errors.New("请选择 Google Cloud 下载的客户端 JSON")
		}
		return b.callDrive(action, map[string]any{"client": req.Client, "redirect": redirect})
	}
	if action == "status" {
		client, err := b.callDrive("client", struct{}{})
		return map[string]any{"configured": client["clientId"] != nil && client["clientId"] != ""}, err
	}
	email, err := b.driveAccount(req.AccountID, action != "check")
	if err != nil {
		return nil, err
	}
	switch action {
	case "connect":
		client, err := b.callDrive("client", struct{}{})
		if err != nil {
			return nil, err
		}
		id, _ := client["clientId"].(string)
		if id == "" {
			return nil, errors.New("请先导入 Google Drive 的 OAuth 客户端")
		}
		login := &driveLogin{
			accountID: req.AccountID, email: email, redirect: redirect, clientID: id,
			state: randHex(32), browser: randHex(32), verifier: oauth2.GenerateVerifier(),
			expires: time.Now().Add(10 * time.Minute),
		}
		b.driveLogin = login
		http.SetCookie(w, &http.Cookie{Name: driveCookie, Value: login.browser, Path: driveCallback,
			HttpOnly: true, Secure: strings.HasPrefix(redirect, "https://"), SameSite: http.SameSiteLaxMode, MaxAge: 600})
		config := oauth2.Config{
			ClientID: id, RedirectURL: redirect,
			Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth"},
			Scopes:   []string{"https://www.googleapis.com/auth/drive"},
		}
		authURL := config.AuthCodeURL(login.state, oauth2.S256ChallengeOption(login.verifier),
			oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.SetAuthURLParam("login_hint", email))
		return map[string]any{"authUrl": authURL}, nil
	case "disconnect":
		b.driveLogin = nil
	case "list", "pin", "delete", "expire", "workflow", "check":
	default:
		return nil, errors.New("未知的 Drive 操作")
	}
	return b.callDrive(action, struct {
		cloudRequest
		Email string `json:"email"`
	}{req, email})
}

func (b *RealBackend) finishDriveLogin(w http.ResponseWriter, r *http.Request) {
	b.driveMu.Lock()
	defer b.driveMu.Unlock()
	back := func(message string) {
		http.Redirect(w, r, "/#drive?"+url.Values{"result": {message}}.Encode(), http.StatusSeeOther)
	}
	login := b.driveLogin
	cookie, err := r.Cookie(driveCookie)
	query := r.URL.Query()
	if err != nil || login == nil || cookie.Value != login.browser || login.state != query.Get("state") ||
		login.redirect != driveRedirect(r) || time.Now().After(login.expires) {
		back("授权已过期或浏览器已更换，请重新连接。")
		return
	}
	b.driveLogin = nil
	http.SetCookie(w, &http.Cookie{Name: driveCookie, Path: driveCallback, MaxAge: -1, HttpOnly: true,
		Secure: strings.HasPrefix(login.redirect, "https://"), SameSite: http.SameSiteLaxMode})
	email, err := b.driveAccount(login.accountID, true)
	if err != nil || email != login.email {
		back("当前账号已变更，请重新连接。")
		return
	}
	if query.Get("error") != "" || query.Get("code") == "" {
		back("已取消 Google Drive 授权。")
		return
	}
	_, err = b.callDrive("authorize", map[string]string{
		"accountId": login.accountID, "email": email, "clientId": login.clientID,
		"code": query.Get("code"), "redirect": login.redirect, "verifier": login.verifier,
	})
	if err != nil {
		back(err.Error())
		return
	}
	back("connected")
}
