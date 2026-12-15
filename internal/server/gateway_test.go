package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/echohuhu/colab-studio/internal/catalog"
	"github.com/echohuhu/colab-studio/internal/console"
	"github.com/echohuhu/colab-studio/internal/host"
	"github.com/echohuhu/colab-studio/internal/plugins"
	"github.com/echohuhu/colab-studio/internal/types"
)

func testApp(t *testing.T) *StudioApp {
	for _, name := range []string{"CC_ACCESS_TEAM", "CC_ACCESS_AUD", "CC_COMFY_AUD", "CC_ACCESS_EMAIL", "CC_UPDATE_DIR"} {
		t.Setenv(name, "")
	}
	app := New(Options{Host: host.New(host.Options{DataDir: t.TempDir()})})
	t.Cleanup(app.Dispose)
	return app
}

func TestConsoleBoundaries(t *testing.T) {
	a := testApp(t)
	raw, err := a.db.Issue(console.Key{Label: "test", Scope: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		handler             http.Handler
		path, header, value string
		want                int
	}{
		{a.Handler, "/api/state", "", "", 200},
		{a.Handler, "/api/state", "X-Forwarded-For", "203.0.113.2", 403},
		{a.Handler, "/api/state", "Origin", "https://attacker.invalid", 403},
		{a.Handler, "/mcp", "", "", 404},
		{a.Comfy, "/", "Cf-Access-Jwt-Assertion", "forged", 403},
		{a.API, "/v1/models", "", "", 401},
		{a.API, "/v1/models", "Authorization", "Bearer " + raw, 200},
		{a.API, "/v1/images/jobs", "Authorization", "Bearer " + raw, 401},
		{a.API, "/api/state", "Authorization", "Bearer " + raw, 404},
	} {
		r := httptest.NewRequest("GET", "http://127.0.0.1:4780"+tc.path, nil)
		r.RemoteAddr = "127.0.0.1:3586"
		if tc.header != "" {
			r.Header.Set(tc.header, tc.value)
		}
		w := httptest.NewRecorder()
		tc.handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s %s: got %d, want %d", tc.path, tc.header, w.Code, tc.want)
		}
	}
	t.Setenv("CC_ACCESS_TEAM", "test")
	if _, err := accessFromEnv(); err == nil {
		t.Fatal("accepted partial Access configuration")
	}
}

func TestPanelKeyBoundaries(t *testing.T) {
	app := testApp(t)
	keys := map[string]string{}
	for _, scope := range []string{"all", "chat", "images", "console:read", "console:manage"} {
		key, err := app.db.Issue(console.Key{Label: "test", Scope: scope})
		if err != nil {
			t.Fatal(err)
		}
		keys[scope] = key
	}
	request := func(scope, method, path, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if raw := keys[scope]; raw != "" {
			r.Header.Set("Authorization", "Bearer "+raw)
		}
		w := httptest.NewRecorder()
		app.API.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s %s: got %d, want %d with no-store", scope, method, path, w.Code, want)
		}
		return w.Body.String()
	}
	const base = "/v1/console/"
	for _, scope := range []string{"", "all", "chat", "images"} {
		request(scope, "GET", base+"state", "", 401)
		request(scope, "POST", base+"deploy", `{}`, 401)
	}
	for _, scope := range []string{"console:read", "console:manage"} {
		for _, path := range []string{"state", "accounts", "sessions", "templates", "stats"} {
			result := request(scope, "GET", base+path, "", 200)
			if !json.Valid([]byte(result)) || strings.Contains(result, `"pendingAdd"`) || strings.Contains(result, `"inputs"`) {
				t.Fatalf("unexpected panel response for %s", path)
			}
		}
		request(scope, "GET", "/v1/models", "", 401)
		request(scope, "POST", "/v1/chat/completions", `{}`, 401)
		request(scope, "GET", "/v1/images/jobs", "", 401)
		request(scope, "GET", base+"runs/unknown", "", 404)
		request(scope, "GET", base+"keys", "", 404)
	}
	for _, path := range []string{"sessions", "sessions/stop", "deploy", "runs/unknown/cancel", "sync"} {
		request("console:read", "POST", base+path, `{}`, 401)
	}
	for _, path := range []string{"keys", "accounts/begin-add", "sessions/test/exec", "secrets/hf_token", "updates"} {
		request("console:manage", "POST", base+path, `{}`, 404)
	}
	request("console:manage", "POST", base+"sessions", `{"accelerator":"unknown"}`, 400)
	request("console:manage", "POST", base+"sessions/stop", `{}`, 400)
	request("console:manage", "POST", base+"sessions/demo/cancel-provision", "", 200)
	request("console:manage", "POST", base+"deploy", `{"templateId":"unknown"}`, 400)
	request("console:manage", "POST", base+"deploy", `{"templateId":"bad"}{}`, 400)
	result := request("console:manage", "POST", base+"deploy", `{"templateId":"x","session_name":"demo"}`, 400)
	if !strings.Contains(result, "session_name") {
		t.Fatal("unknown option was ignored")
	}
	entries, err := catalog.List(app.db)
	if err != nil || len(entries) == 0 {
		t.Fatalf("catalog: %v", err)
	}
	payload, _ := json.Marshal(map[string]string{"templateId": entries[0].ID})
	if result := request("console:manage", "POST", base+"deploy", string(payload), 400); !strings.Contains(result, "账号") {
		t.Fatal("saved template did not reach the deployment account check")
	}
	if err := app.db.Revoke(keys["console:manage"][:13]); err != nil {
		t.Fatal(err)
	}
	request("console:manage", "GET", base+"state", "", 401)
}

func TestPanelSnapshotPrivacy(t *testing.T) {
	snap := types.AppStateSnapshot{
		Settings:   types.AppSettings{ProxyURL: "private-proxy"},
		PendingAdd: &types.PendingAccountAdd{AuthURL: "private-link"},
		Runs: []types.PluginRun{{
			RunID: "run-test", State: "ready", Logs: []string{"private-log"},
			Inputs:  map[string]any{"alias": "demo", "model_url": "private-url"},
			Outputs: map[string]any{"result": "private-output"},
		}},
	}
	data, err := json.Marshal(panelState(snap))
	if err != nil || bytes.Contains(data, []byte("private-")) || !bytes.Contains(data, []byte(`"model":"demo"`)) {
		t.Fatal("panel snapshot leaked private details or lost the active model")
	}
}

func TestBundledTemplateInputs(t *testing.T) {
	app := testApp(t)
	entries, err := catalog.List(app.db)
	if err != nil || len(entries) < 7 {
		t.Fatalf("catalog: %v (%d)", err, len(entries))
	}
	for _, entry := range entries {
		if err := entry.Validate(); err != nil {
			t.Errorf("%s: %v", entry.ID, err)
		}
		found := false
		for _, plugin := range app.Backend.ListPlugins() {
			if plugin.ID != entry.PluginID {
				continue
			}
			found = true
			entry.Inputs["alias"] = entry.Alias
			valid, err := plugins.ValidateRunInputs(plugin, entry.Inputs)
			if err != nil || valid["alias"] != entry.Alias {
				t.Errorf("%s: incompatible plugin inputs: %v", entry.ID, err)
			}
			for field := range entry.Inputs {
				if _, ok := valid[field]; !ok {
					t.Errorf("%s: dropped %s", entry.ID, field)
				}
			}
		}
		if !found {
			t.Errorf("missing plugin %s", entry.PluginID)
		}
	}
}

func TestSavedTemplateDropsPluginSecrets(t *testing.T) {
	app := testApp(t)
	payload := `{"name":"private","alias":"test","pluginId":"llama-cpp","gpu":"T4","inputs":{"repo":"demo/model","api_key":"one-time-value"}}`
	r := httptest.NewRequest("PUT", "http://127.0.0.1:4780/api/templates/personal", strings.NewReader(payload))
	r.RemoteAddr = "127.0.0.1:3456"
	w := httptest.NewRecorder()
	app.Handler.ServeHTTP(w, r)
	if w.Code != 200 || strings.Contains(w.Body.String(), "one-time-value") {
		t.Fatal("template was rejected or returned a secret")
	}
	var saved catalog.Template
	if err := app.db.Get("template", "personal", &saved); err != nil || saved.Inputs["api_key"] != nil || saved.Inputs["repo"] != "demo/model" {
		t.Fatal("secret filtering failed")
	}
}

func TestStreamingProxy(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, key := range []string{"Authorization", "Cookie", "Cf-Access-Jwt-Assertion", "X-Api-Key", "X-Forwarded-For"} {
			if r.Header.Get(key) != "" {
				t.Errorf("leaked %s", key)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "untrusted")
		fmt.Fprint(w, `data: {"usage":{"prompt_tokens":5,`)
		w.(http.Flusher).Flush()
		fmt.Fprint(w, "\"completion_tokens\":7}}\n\ndata: [DONE]\n\n")
	}))
	defer backend.Close()
	meter := &usageMeter{}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`))
	for _, key := range []string{"Authorization", "Cookie", "Cf-Access-Jwt-Assertion", "X-Api-Key", "X-Forwarded-For"} {
		r.Header.Set(key, "secret")
	}
	w := httptest.NewRecorder()
	proxy(backend.URL, nil, meter).ServeHTTP(w, r)
	if w.Code != 200 || !w.Flushed || w.Header().Get("Set-Cookie") != "" || !strings.Contains(w.Body.String(), "[DONE]") || meter.prompt != 5 || meter.generated != 7 {
		t.Fatalf("unexpected response %d %s usage %+v", w.Code, w.Body, meter)
	}
}

func TestWebSocketUpgrade(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/ws?clientId=1" || r.Header.Get("Sec-WebSocket-Key") != "example" {
			t.Error("handshake headers or path lost")
		}
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(4 * time.Second))
		fmt.Fprint(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		io.CopyN(c, rw.Reader, 4)
	}))
	defer upstream.Close()
	gateway := httptest.NewServer(proxy(upstream.URL, nil, nil))
	defer gateway.Close()
	c, err := net.Dial("tcp", gateway.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, "GET /ws?clientId=1 HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: example\r\n\r\n")
	reader := bufio.NewReader(c)
	res, err := http.ReadResponse(reader, nil)
	if err != nil || res.StatusCode != 101 {
		t.Fatalf("upgrade: %v %v", err, res)
	}
	fmt.Fprint(c, "ping")
	var reply [4]byte
	if _, err := io.ReadFull(reader, reply[:]); err != nil || !bytes.Equal(reply[:], []byte("ping")) {
		t.Fatalf("echo: %q %v", reply, err)
	}
}

func TestQueueCancellation(t *testing.T) {
	var q requestQueue
	q.resize(1)
	if err := q.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := q.acquire(ctx); err == nil {
		t.Fatal("cancelled request admitted")
	}
	q.release()
	if len(q.pending) != 0 || q.running != 0 {
		t.Fatal("queue slot leaked")
	}
}

func TestNonStreamingMeter(t *testing.T) {
	data, _ := json.Marshal(map[string]any{"usage": map[string]int{"input_tokens": 10, "output_tokens": 2}})
	meter := &usageMeter{}
	resp := &meteredBody{ReadCloser: io.NopCloser(bytes.NewReader(data)), meter: meter}
	got, err := io.ReadAll(resp)
	if err != nil || !bytes.Equal(data, got) || meter.prompt != 10 || meter.generated != 2 {
		t.Fatal("non-stream usage missing")
	}
}
