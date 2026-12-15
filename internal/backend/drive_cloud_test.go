package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

type driveHelper struct {
	*simulatedColab
	exchanges []map[string]string
}

func (f *driveHelper) RunAccountHelper(op string, args []string, stdin string, out any) error {
	if op != "drive" {
		return f.simulatedColab.RunAccountHelper(op, args, stdin, out)
	}
	if args[0] == "authorize" {
		var fields map[string]string
		if err := json.Unmarshal([]byte(stdin), &fields); err != nil {
			return err
		}
		f.exchanges = append(f.exchanges, fields)
	}
	return json.Unmarshal([]byte(`{"ok":true,"clientId":"client","connected":true}`), out)
}

func TestDriveWithoutRuntime(t *testing.T) {
	f := &driveHelper{simulatedColab: newSimulation()}
	b := simulator(t, t.TempDir(), f.simulatedColab)
	b.accounts[0].Email = "drive@example.com"
	b.cli = f
	handler := b.DriveHandler()
	post := func(action, id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "https://console.test/api/drive/cloud/"+action,
			strings.NewReader(`{"accountId":"`+id+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	if post("list", "other").Code != 400 || post("list", "test").Code != 200 || f.count != 0 {
		t.Fatal("Drive should only need the selected account")
	}
	w := post("connect", "test")
	var result struct{ AuthURL string }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(w.Result().Cookies()) != 1 {
		t.Fatalf("connect failed: %v", err)
	}
	auth, err := url.Parse(result.AuthURL)
	if err != nil || auth.Host != "accounts.google.com" {
		t.Fatal("missing Google authorization URL")
	}
	q := auth.Query()
	cookie := w.Result().Cookies()[0]
	if q.Get("redirect_uri") != "https://console.test"+driveCallback || q.Get("code_challenge_method") != "S256" ||
		!cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatal("invalid redirect, PKCE or browser binding")
	}
	callback := func(state string, includeCookie bool) {
		req := httptest.NewRequest("GET", q.Get("redirect_uri")+"?code=temporary&state="+state, nil)
		if includeCookie {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != 303 || strings.Contains(rec.Header().Get("Location"), "temporary") {
			t.Fatal("unsafe callback redirect")
		}
	}
	callback("invalid", true)
	callback(q.Get("state"), false)
	if len(f.exchanges) != 0 {
		t.Fatal("accepted an unbound OAuth callback")
	}
	callback(q.Get("state"), true)
	callback(q.Get("state"), true)
	if len(f.exchanges) != 1 || oauth2.S256ChallengeFromVerifier(f.exchanges[0]["verifier"]) != q.Get("code_challenge") ||
		f.exchanges[0]["email"] != b.accounts[0].Email {
		t.Fatal("expected a single exchange for the original account and verifier")
	}
}
