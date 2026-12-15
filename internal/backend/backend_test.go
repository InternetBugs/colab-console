package backend_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/echohuhu/colab-studio/internal/backend"
	"github.com/echohuhu/colab-studio/internal/host"
	"github.com/echohuhu/colab-studio/internal/server"
	"github.com/echohuhu/colab-studio/internal/types"
)

func setupFakePythonModules(t *testing.T, pkgDir, stateDir string) {
	t.Helper()
	_ = os.MkdirAll(filepath.Join(pkgDir, "google", "oauth2"), 0o755)
	_ = os.MkdirAll(filepath.Join(pkgDir, "google", "auth", "transport"), 0o755)
	_ = os.MkdirAll(filepath.Join(pkgDir, "colab_cli"), 0o755)

	keyringPath := filepath.Join(stateDir, "fake_keyring.json")
	serverStatePath := filepath.Join(stateDir, "server_state.json")

	kpLit, _ := json.Marshal(keyringPath)
	spLit, _ := json.Marshal(serverStatePath)

	_ = os.WriteFile(filepath.Join(pkgDir, "keyring.py"), []byte(fmt.Sprintf(`import json, os
PATH = %s
class FailKeyring: pass
class _Err:
    class PasswordDeleteError(Exception): pass
errors = _Err()
def _load():
    if os.path.exists(PATH):
        return json.load(open(PATH))
    return {}
def _save(d):
    os.makedirs(os.path.dirname(PATH), exist_ok=True)
    json.dump(d, open(PATH, "w"))
def get_keyring():
    return object()
def get_password(svc, usr):
    return _load().get(svc + ":" + usr)
def set_password(svc, usr, val):
    d = _load()
    d[svc + ":" + usr] = val
    _save(d)
def delete_password(svc, usr):
    d = _load()
    d.pop(svc + ":" + usr, None)
    _save(d)
`, string(kpLit))), 0o644)

	_ = os.WriteFile(filepath.Join(pkgDir, "requests.py"), []byte(`class _Resp:
    def __init__(self, status_code, body):
        self.status_code = status_code
        self._body = body
        self.text = ""
    def json(self):
        return self._body
def get(url, params=None, timeout=10):
    if "tokeninfo" in url:
        return _Resp(200, {"email": "fake-pro@gmail.com"})
    return _Resp(404, {})
`), 0o644)

	_ = os.WriteFile(filepath.Join(pkgDir, "google", "__init__.py"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "google", "auth", "__init__.py"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "google", "auth", "transport", "__init__.py"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "google", "oauth2", "__init__.py"), nil, 0o644)

	_ = os.WriteFile(filepath.Join(pkgDir, "google", "oauth2", "credentials.py"), []byte(`import json
class Credentials:
    def __init__(self, raw):
        self._raw = raw
        self.valid = True
        self.token = "fake-access-token"
    @classmethod
    def from_authorized_user_info(cls, data):
        return cls(data)
    def refresh(self, req):
        self.valid = True
    def to_json(self):
        return json.dumps(self._raw)
`), 0o644)

	_ = os.WriteFile(filepath.Join(pkgDir, "google", "auth", "transport", "requests.py"), []byte(`import json, os
class Request: pass
class _Resp:
    def __init__(self, status_code, data=None, text=None):
        self.status_code = status_code
        self._data = data
        self.text = text if text is not None else json.dumps(data or {})
    def json(self):
        return self._data
class AuthorizedSession:
    def __init__(self, creds):
        self.creds = creds
    def get(self, url, **kw):
        if "ccu-info" in url:
            return _Resp(200, text=")]}'\n" + json.dumps({"currentBalance": 72.5, "consumptionRateHourly": 11.7, "assignmentsCount": 1}))
        if "colaboratory.googleapis.com" in url:
            if os.environ.get("FAKE_COLAB_API_ENABLED") == "1":
                if url.endswith("/subscription"):
                    return _Resp(200, {"subscriptionTier": "SUBSCRIPTION_TIER_PRO_PLUS"})
                if url.endswith("/runtimespecs"):
                    return _Resp(200, {"runtimeSpecs": [
                        {"accelerator": "A100", "shape": "SHAPE_STANDARD", "eligible": True},
                        {"accelerator": "T4", "shape": "SHAPE_STANDARD", "eligible": True},
                    ]})
                if url.endswith("/runtimes"):
                    return _Resp(200, {"runtimes": []})
            return _Resp(403, {"error": {"status": "PERMISSION_DENIED"}})
        return _Resp(404, {})
`), 0o644)

	_ = os.WriteFile(filepath.Join(pkgDir, "colab_cli", "__init__.py"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "colab_cli", "client.py"), []byte(fmt.Sprintf(`import json, os
SRV_PATH = %s
class Prod: pass
class _Enum:
    def __init__(self, v):
        self.name = v
        self.value = v
class _Assign:
    def __init__(self, d):
        self.endpoint = d["endpoint"]
        self.accelerator = _Enum(d["accelerator"])
        self.variant = _Enum(d["variant"])
        self.machine_shape = _Enum(d["shape"])
class Client:
    def __init__(self, env, sess):
        pass
    def list_assignments(self):
        if not os.path.exists(SRV_PATH):
            return []
        d = json.load(open(SRV_PATH))
        return [_Assign(a) for a in d.get("assignments", [])]
    def unassign(self, endpoint):
        if not os.path.exists(SRV_PATH):
            return
        d = json.load(open(SRV_PATH))
        d["assignments"] = [a for a in d.get("assignments", []) if a["endpoint"] != endpoint]
        json.dump(d, open(SRV_PATH, "w"))
`, string(spLit))), 0o644)
}

func TestRealBackendLifecycleHTTPAndMCP(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "state")
	homeDir := filepath.Join(tmpDir, "home")
	dataDir := filepath.Join(tmpDir, "data")
	pkgDir := filepath.Join(tmpDir, "fake_pkgs")
	_ = os.MkdirAll(stateDir, 0o755)
	_ = os.MkdirAll(homeDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)
	setupFakePythonModules(t, pkgDir, stateDir)

	_ = os.WriteFile(filepath.Join(stateDir, "fake_keyring.json"), []byte(`{
  "google-colab-cli:oauth_token": "{\"refresh_token\":\"fake-rt\",\"client_id\":\"fake-cid\",\"client_secret\":\"fake-sec\",\"token_uri\":\"https://oauth2.googleapis.com/token\"}"
}`), 0o644)

	_ = os.WriteFile(filepath.Join(stateDir, "server_state.json"), []byte(`{
  "alloc_count": 0,
  "assignments": [
    {
      "endpoint": "m-s-orphan-01",
      "accelerator": "T4",
      "shape": "Standard",
      "variant": "GPU",
      "vram_mib": 15360
    }
  ]
}`), 0o644)

	fakePythonBin := filepath.Join(tmpDir, "fake-python")
	_ = os.WriteFile(fakePythonBin, []byte(fmt.Sprintf("#!/usr/bin/env bash\nPYTHONPATH=%q exec python3 \"$@\"\n", pkgDir)), 0o755)

	shimSrc, err := filepath.Abs(filepath.Join("..", "..", "tests", "fake", "colab_shim.py"))
	if err != nil {
		t.Fatalf("abs shim path: %v", err)
	}
	fakeColabBin := filepath.Join(tmpDir, "colab")
	_ = os.WriteFile(fakeColabBin, []byte(fmt.Sprintf("#!/usr/bin/env bash\nFAKE_COLAB_STATE_DIR=%q exec python3 %q \"$@\"\n", stateDir, shimSrc)), 0o755)

	useProxy := false
	host1 := host.New(host.Options{
		DataDir:        dataDir,
		ColabBin:       fakeColabBin,
		ColabPython:    fakePythonBin,
		UseSystemProxy: &useProxy,
		ExtraEnv: map[string]string{
			"HOME":                   homeDir,
			"PYTHONPATH":             pkgDir,
			"FAKE_COLAB_STATE_DIR":   stateDir,
			"FAKE_COLAB_API_ENABLED": "0",
		},
	})
	b1 := backend.NewRealBackend(backend.Options{Host: host1, Port: 4780})
	var spawnedPID int
	t.Cleanup(func() {
		if spawnedPID > 0 {
			if p, err := os.FindProcess(spawnedPID); err == nil {
				_ = p.Kill()
			}
		}
		b1.Dispose()
	})

	// 1. Adopt active account and confirm 403 Official API gracefully falls back to CLI
	snap, err := b1.AdoptActiveAccount("Fake Pro Account")
	if err != nil {
		t.Fatalf("AdoptActiveAccount failed: %v", err)
	}
	if len(snap.Accounts) != 1 || snap.Accounts[0].Email != "fake-pro@gmail.com" || snap.Accounts[0].APIStatus != "fallback_cli" {
		t.Fatalf("unexpected account summary: %+v", snap.Accounts)
	}
	if snap.Accounts[0].Usage == nil || snap.Accounts[0].Usage.Balance != 72.5 {
		t.Fatalf("unexpected usage: %+v", snap.Accounts[0].Usage)
	}
	orphanFound := false
	for _, s := range snap.Sessions {
		if s.IsOrphan && s.Endpoint == "m-s-orphan-01" {
			orphanFound = true
		}
	}
	if !orphanFound {
		t.Fatalf("expected orphan m-s-orphan-01 in sessions: %+v", snap.Sessions)
	}

	// 2. Provision with minVramMib=70000 -> attempt 1 (40GB) -> stop -> attempt 2 (80GB)
	sess, err := b1.ProvisionSession(types.ProvisionSpec{
		Name:            "qwen38-real-test",
		Accelerator:     types.AcceleratorA100,
		HighMem:         false,
		MinVramMib:      70000,
		MaxAttempts:     3,
		AutoStopMinutes: 120,
		IdleStopMinutes: 30,
	})
	if err != nil {
		t.Fatalf("ProvisionSession failed: %v", err)
	}
	if sess.VramTotalMib != 81920 || sess.Watchdog == nil || sess.Watchdog.DeadlineEpoch == nil {
		t.Fatalf("unexpected provisioned session: %+v", sess)
	}

	// 3. Extend watchdog
	if _, err := b1.ExtendWatchdog("qwen38-real-test", 60); err != nil {
		t.Fatalf("ExtendWatchdog failed: %v", err)
	}

	// 4. Start run with secret api_key -> confirm completion & CLI history redaction
	autoFwd := false
	run, err := b1.StartRun(types.RunStartRequest{
		PluginID:    "llama-cpp",
		SessionName: "qwen38-real-test",
		Inputs: map[string]any{
			"repo":    "orcarouter/Qwen3.8-27B-Uncensored-GGUF",
			"api_key": "sk-super-secret-value-9999",
			"port":    8000,
		},
		AutoForwardLocal: &autoFwd,
	})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var readyRun types.PluginRun
	for time.Now().Before(deadline) {
		st := b1.GetStateSnapshot()
		for _, r := range st.Runs {
			if r.RunID == run.RunID && r.State == "ready" {
				readyRun = r
				break
			}
		}
		if readyRun.State == "ready" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if readyRun.State != "ready" || readyRun.Outputs["quant"] != "Q8_0" {
		t.Fatalf("run not ready: %+v", readyRun)
	}

	histPath := filepath.Join(homeDir, ".config", "colab-cli", "history", "qwen38-real-test.jsonl")
	histBytes, err := os.ReadFile(histPath)
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	histText := string(histBytes)
	if strings.Contains(histText, "sk-super-secret-value-9999") || !strings.Contains(histText, "***") {
		t.Fatalf("expected secret redacted from history: %s", histText)
	}

	metaPath := filepath.Join(stateDir, "fake_vm_fs", "runs", run.RunID, "meta.json")
	if metaRaw, err := os.ReadFile(metaPath); err == nil {
		var meta struct {
			PID int `json:"pid"`
		}
		_ = json.Unmarshal(metaRaw, &meta)
		spawnedPID = meta.PID
	}

	// 5. Simulate server restart via server.New + httptest.Server
	b1.Dispose()

	host2 := host.New(host.Options{
		DataDir:        dataDir,
		ColabBin:       fakeColabBin,
		ColabPython:    fakePythonBin,
		UseSystemProxy: &useProxy,
		ExtraEnv: map[string]string{
			"HOME":                   homeDir,
			"PYTHONPATH":             pkgDir,
			"FAKE_COLAB_STATE_DIR":   stateDir,
			"FAKE_COLAB_API_ENABLED": "1",
		},
	})
	app := server.New(server.Options{EnableMCP: true, Host: host2, Port: 4780, AutoSync: false})
	defer app.Dispose()
	ts := httptest.NewServer(app.Handler)
	defer ts.Close()

	recovered := app.Backend.SyncAll()
	if recovered.Accounts[0].APIStatus != "ok" || recovered.Accounts[0].Tier != types.TierProPlus {
		t.Fatalf("unexpected recovered account: %+v", recovered.Accounts[0])
	}
	var reattached *types.PluginRun
	for i := range recovered.Runs {
		if recovered.Runs[i].RunID == run.RunID {
			reattached = &recovered.Runs[i]
			break
		}
	}
	if reattached == nil || !reattached.Reattached || reattached.State != "ready" || len(reattached.Logs) == 0 {
		t.Fatalf("expected reattached ready run, got %+v", reattached)
	}

	// Verify embedded UI is served on /
	uiResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != 200 || !strings.Contains(string(uiBody), "<div id=\"root\">") {
		t.Fatalf("unexpected UI response (%d): %s", uiResp.StatusCode, string(uiBody))
	}

	// Verify REST /api/state contains no null slice fields for React compatibility
	stateResp, err := http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	stateRaw, _ := io.ReadAll(stateResp.Body)
	_ = stateResp.Body.Close()
	for _, forbidden := range []string{`"eligibleSpecs":null`, `"accounts":null`, `"sessions":null`, `"localTunnels":null`, `"runs":null`, `"plugins":null`} {
		if strings.Contains(string(stateRaw), forbidden) {
			t.Fatalf("unexpected null slice %s in /api/state: %s", forbidden, string(stateRaw))
		}
	}

	// Verify /mcp endpoints
	mcpCall := func(payload map[string]any) map[string]any {
		raw, _ := json.Marshal(payload)
		resp, err := http.Post(ts.URL+"/mcp", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("POST /mcp status=%d", resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode mcp: %v", err)
		}
		return out
	}

	_ = mcpCall(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	listResp := mcpCall(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	resMap, _ := listResp["result"].(map[string]any)
	toolsSlice, _ := resMap["tools"].([]any)
	deployFound := false
	for _, item := range toolsSlice {
		if m, ok := item.(map[string]any); ok && m["name"] == "colab_deploy_model" {
			deployFound = true
		}
	}
	if !deployFound {
		t.Fatalf("colab_deploy_model not found in MCP tools/list")
	}

	overResp := mcpCall(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "colab_get_overview", "arguments": map[string]any{}},
	})
	if overResp["error"] != nil {
		t.Fatalf("colab_get_overview failed: %+v", overResp)
	}

	// 6. Stop [?] orphan via REST endpoint POST /api/sessions/stop
	stopBody, _ := json.Marshal(map[string]string{
		"endpoint":  "m-s-orphan-01",
		"accountId": recovered.Accounts[0].ID,
	})
	stopResp, err := http.Post(ts.URL+"/api/sessions/stop", "application/json", bytes.NewReader(stopBody))
	if err != nil {
		t.Fatalf("POST /api/sessions/stop: %v", err)
	}
	var afterStop types.AppStateSnapshot
	_ = json.NewDecoder(stopResp.Body).Decode(&afterStop)
	_ = stopResp.Body.Close()
	for _, s := range afterStop.Sessions {
		if s.Endpoint == "m-s-orphan-01" {
			t.Fatalf("expected orphan m-s-orphan-01 to be stopped")
		}
	}
}
