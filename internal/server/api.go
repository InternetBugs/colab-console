package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/echohuhu/colab-studio/internal/backend"
	"github.com/echohuhu/colab-studio/internal/hf"
	"github.com/echohuhu/colab-studio/internal/types"
)

func jsonResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, status int, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	jsonResponse(w, status, map[string]any{"ok": false, "error": msg})
}

func readJSONBody(r *http.Request, dst any, allowEmpty bool) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("empty JSON body")
	}
	return json.Unmarshal([]byte(trimmed), dst)
}

func mountAPIRoutes(mux *http.ServeMux, b *backend.RealBackend) {
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "mode": types.BackendModeReal})
	})

	mux.HandleFunc("GET /api/env", func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, b.GetEnvironment())
	})

	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, b.GetStateSnapshot())
	})

	mux.HandleFunc("POST /api/sync", func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, b.SyncAll())
	})

	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		sendSSE := func(ev string, payload any) bool {
			raw, err := json.Marshal(payload)
			if err != nil {
				return false
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, string(raw)); err != nil {
				return false
			}
			flusher.Flush()
			return true
		}

		ch, unsub := b.Subscribe()
		defer unsub()

		if !sendSSE("state", b.GetStateSnapshot()) {
			return
		}

		keepAlive := time.NewTicker(15 * time.Second)
		defer keepAlive.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case snap := <-ch:
				if !sendSSE("state", snap) {
					return
				}
			case <-keepAlive.C:
				if _, err := fmt.Fprintf(w, "event: ping\ndata: %d\n\n", time.Now().UnixMilli()); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	})

	mux.HandleFunc("POST /api/env/install-cli", func(w http.ResponseWriter, _ *http.Request) {
		ok, logs := b.InstallColabCli()
		jsonResponse(w, http.StatusOK, map[string]any{"ok": ok, "logs": logs})
	})

	mux.HandleFunc("POST /api/env/ssh-keygen", func(w http.ResponseWriter, _ *http.Request) {
		ok, p, msg, err := b.GenerateSshKey()
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, err)
			return
		}
		jsonResponse(w, http.StatusOK, map[string]any{"ok": ok, "path": p, "message": msg})
	})

	// Accounts & Secrets
	mux.HandleFunc("POST /api/accounts/adopt", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Label string `json:"label"`
		}
		_ = readJSONBody(r, &body, true)
		snap, err := b.AdoptActiveAccount(body.Label)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, snap)
	})

	mux.HandleFunc("POST /api/accounts/begin-add", func(w http.ResponseWriter, _ *http.Request) {
		fid, aurl, err := b.BeginAddAccount()
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, map[string]string{"flowId": fid, "authUrl": aurl})
	})

	mux.HandleFunc("POST /api/accounts/submit-code", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FlowID string `json:"flowId"`
			Code   string `json:"code"`
			Label  string `json:"label"`
		}
		if err := readJSONBody(r, &body, false); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		snap, err := b.SubmitAddAccountCode(body.FlowID, body.Code, body.Label)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, snap)
	})

	mux.HandleFunc("POST /api/accounts/cancel-add", func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, b.CancelAddAccount())
	})

	mux.HandleFunc("POST /api/accounts/refresh-usage", func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, b.RefreshUsage())
	})

	mux.HandleFunc("POST /api/accounts/{id}/use", func(w http.ResponseWriter, r *http.Request) {
		id, _ := url.PathUnescape(r.PathValue("id"))
		snap, err := b.UseAccount(id)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, snap)
	})

	mux.HandleFunc("DELETE /api/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := url.PathUnescape(r.PathValue("id"))
		snap, err := b.RemoveAccount(id)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, snap)
	})

	mux.HandleFunc("POST /api/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		name, _ := url.PathUnescape(r.PathValue("name"))
		var body struct {
			Value string `json:"value"`
		}
		if err := readJSONBody(r, &body, false); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		if err := b.SetSecret(name, body.Value); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("DELETE /api/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		name, _ := url.PathUnescape(r.PathValue("name"))
		if err := b.DeleteSecret(name); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
	})

	// Sessions & Watchdog
	mux.HandleFunc("POST /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		var body types.ProvisionSpec
		if err := readJSONBody(r, &body, false); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		sess, err := b.ProvisionSession(body)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, sess)
	})

	mux.HandleFunc("POST /api/sessions/stop", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SessionName string `json:"sessionName"`
			Endpoint    string `json:"endpoint"`
			AccountID   string `json:"accountId"`
		}
		if err := readJSONBody(r, &body, false); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		snap, err := b.StopSession(body.SessionName, body.Endpoint, body.AccountID)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, snap)
	})

	mux.HandleFunc("POST /api/sessions/reattach", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SessionName string `json:"sessionName"`
		}
		_ = readJSONBody(r, &body, true)
		jsonResponse(w, http.StatusOK, b.ReattachSessions(body.SessionName))
	})

	mux.HandleFunc("POST /api/sessions/{name}/cancel-provision", func(w http.ResponseWriter, r *http.Request) {
		name, _ := url.PathUnescape(r.PathValue("name"))
		b.CancelProvision(name)
		jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/sessions/{name}/extend", func(w http.ResponseWriter, r *http.Request) {
		name, _ := url.PathUnescape(r.PathValue("name"))
		body := struct {
			Minutes int `json:"minutes"`
		}{Minutes: 120}
		_ = readJSONBody(r, &body, true)
		if body.Minutes == 0 {
			body.Minutes = 120
		}
		snap, err := b.ExtendWatchdog(name, body.Minutes)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, snap)
	})

	mux.HandleFunc("POST /api/sessions/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		name, _ := url.PathUnescape(r.PathValue("name"))
		var body struct {
			Code     string `json:"code"`
			TimeoutS int    `json:"timeoutS"`
		}
		if err := readJSONBody(r, &body, false); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		res, err := b.ExecuteCodeOnSession(name, body.Code, body.TimeoutS)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, map[string]any{
			"stdout":   res.Stdout,
			"stderr":   res.Stderr,
			"exitCode": res.ExitCode,
		})
	})

	// Tunnels
	mux.HandleFunc("POST /api/tunnels/local", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SessionName string `json:"sessionName"`
			VMPort      int    `json:"vmPort"`
			LocalPort   int    `json:"localPort"`
		}
		if err := readJSONBody(r, &body, false); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		tun, err := b.OpenLocalTunnel(body.SessionName, body.VMPort, body.LocalPort)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, tun)
	})

	mux.HandleFunc("DELETE /api/tunnels/local/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := url.PathUnescape(r.PathValue("id"))
		jsonResponse(w, http.StatusOK, b.CloseLocalTunnel(id))
	})

	// Plugins & Hugging Face
	mux.HandleFunc("GET /api/plugins", func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, map[string]any{"plugins": b.ListPlugins()})
	})

	mux.HandleFunc("POST /api/plugins/import", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SourceDir string `json:"sourceDir"`
		}
		if err := readJSONBody(r, &body, false); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		m, err := b.ImportPlugin(body.SourceDir)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, m)
	})

	mux.HandleFunc("GET /api/hf/inspect", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		repo := q.Get("repo")
		if repo == "" {
			repo = "unsloth/Qwen3.8-27B-GGUF"
		}
		quant := q.Get("quant")
		if quant == "" {
			quant = "auto"
		}
		ctxVal, _ := strconv.Atoi(q.Get("ctx"))
		kvRaw := q.Get("kv")
		if kvRaw == "" || kvRaw == "auto" {
			kvRaw = ""
		}
		mmprojPref := q.Get("mmproj")
		if mmprojPref == "" {
			mmprojPref = "auto"
		}
		snap := b.GetStateSnapshot()
		var hfToken string
		if snap.HasHfToken {
			hfToken = b.GetOptionalSecret("hf_token")
		}
		res, err := hf.InspectRepo(repo, hf.InspectOptions{
			Revision:   q.Get("revision"),
			LazyMode:   q.Get("lazy_mode"),
			HfToken:    hfToken,
			HfEndpoint: snap.Settings.HfEndpoint,
			ProxyURL:   snap.Settings.ProxyURL,
			Quant:      quant,
			Ctx:        ctxVal,
			Kv:         kvRaw,
			MmprojPref: mmprojPref,
		})
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, res)
	})

	mux.HandleFunc("GET /api/hf/search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		snap := b.GetStateSnapshot()
		var hfToken string
		if snap.HasHfToken {
			hfToken = b.GetOptionalSecret("hf_token")
		}
		models := hf.SearchModels(q, snap.Settings.HfEndpoint, snap.Settings.ProxyURL, hfToken)
		jsonResponse(w, http.StatusOK, map[string]any{"models": models})
	})

	// Plugin runs
	mux.HandleFunc("POST /api/runs", func(w http.ResponseWriter, r *http.Request) {
		var body types.RunStartRequest
		if err := readJSONBody(r, &body, false); err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		run, err := b.StartRun(body)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, run)
	})

	mux.HandleFunc("POST /api/runs/{runId}/cancel", func(w http.ResponseWriter, r *http.Request) {
		runID, _ := url.PathUnescape(r.PathValue("runId"))
		cancel := b.CancelRun
		if r.URL.Query().Get("deploymentOnly") == "true" {
			cancel = b.CancelDeployment
		}
		snap, err := cancel(runID)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, snap)
	})

	mux.HandleFunc("PATCH /api/settings", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1024*1024))
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		next, err := b.UpdateSettings(raw)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, err)
			return
		}
		jsonResponse(w, http.StatusOK, next)
	})
}
