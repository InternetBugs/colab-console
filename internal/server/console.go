package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/echohuhu/colab-studio/internal/catalog"
	"github.com/echohuhu/colab-studio/internal/console"
	"github.com/echohuhu/colab-studio/internal/types"
)

type preferences struct {
	Concurrency   int    `json:"concurrency"`
	RetentionDays int    `json:"retentionDays"`
	Transport     string `json:"transport"`
	TelegramChat  string `json:"telegramChat"`
	Webhook       bool   `json:"webhook"`
}

func (a *StudioApp) config() preferences {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return a.preferences
}

func (a *StudioApp) apply(p preferences) {
	a.preferences = p
	a.queue.resize(p.Concurrency)
	a.images.SetLimits(p.Concurrency, p.RetentionDays)
}

// Strip manifest-declared secrets before validation and persistence. A
// deployment can pass them to the worker once, without saving them in SQLite.
func (a *StudioApp) templateSecrets(t catalog.Template) (map[string]any, error) {
	for _, plugin := range a.Backend.ListPlugins() {
		if plugin.ID != t.PluginID {
			continue
		}
		secrets := make(map[string]any)
		for _, field := range plugin.Inputs {
			if field.Type != "secret" {
				continue
			}
			if value, ok := t.Inputs[field.ID]; ok {
				delete(t.Inputs, field.ID)
				if value == "" {
					continue
				}
				if _, ok := value.(string); !ok {
					return nil, errors.New("插件密钥需要文本格式")
				}
				secrets[field.ID] = value
			}
		}
		return secrets, nil
	}
	return nil, fmt.Errorf("未找到插件 %q", t.PluginID)
}

func jsonRoutes(mux *http.ServeMux) func(string, func(*http.Request) (any, error)) {
	return func(path string, fn func(*http.Request) (any, error)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			out, err := fn(r)
			if err != nil {
				jsonErr(w, 400, err)
				return
			}
			if out == nil {
				out = map[string]bool{"ok": true}
			}
			jsonResponse(w, 200, out)
		})
	}
}

func (a *StudioApp) mountConsole(mux *http.ServeMux, opts Options, access bool, port int) {
	db := a.db
	handle := jsonRoutes(mux)
	endpoint := func(name string, n int) string {
		if v := strings.TrimRight(os.Getenv(name), "/"); v != "" {
			return v
		}
		return fmt.Sprintf("http://127.0.0.1:%d", n)
	}
	handle("GET /api/console", func(*http.Request) (any, error) {
		return map[string]any{"version": opts.Version, "access": access, "mcp": opts.EnableMCP,
			"apiUrl": endpoint("CC_API_URL", port+1), "comfyUrl": endpoint("CC_COMFY_URL", port+2), "preferences": a.config()}, nil
	})
	handle("PUT /api/preferences", func(r *http.Request) (any, error) {
		var p preferences
		if err := readJSONBody(r, &p, false); err != nil {
			return nil, err
		}
		if p.Concurrency < 1 || p.Concurrency > 16 || p.RetentionDays < 0 || p.RetentionDays > 3650 ||
			(p.Transport != "auto" && p.Transport != "ssh" && p.Transport != "task") {
			return nil, errors.New("请检查并发数、图片保存天数和传输方式")
		}
		a.configMu.Lock()
		defer a.configMu.Unlock()
		if err := db.Put("settings", "preferences", p); err != nil {
			return nil, err
		}
		a.apply(p)
		return p, nil
	})
	handle("GET /api/keys", func(*http.Request) (any, error) { return db.Keys() })
	handle("POST /api/keys", func(r *http.Request) (any, error) {
		var k console.Key
		if err := readJSONBody(r, &k, false); err != nil {
			return nil, err
		}
		key, err := db.Issue(k)
		return map[string]string{"key": key}, err
	})
	handle("DELETE /api/keys/{id}", func(r *http.Request) (any, error) { return nil, db.Revoke(r.PathValue("id")) })
	handle("GET /api/chats", func(*http.Request) (any, error) { return db.List("chat") })
	handle("PUT /api/chats/{id}", func(r *http.Request) (any, error) {
		var chat map[string]json.RawMessage
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<20)).Decode(&chat); err != nil {
			return nil, err
		}
		if len(chat["messages"]) == 0 || chat["messages"][0] != '[' {
			return nil, errors.New("缺少对话记录")
		}
		id := r.PathValue("id")
		chat["id"], _ = json.Marshal(id)
		chat["updatedAt"], _ = json.Marshal(time.Now().UTC())
		return chat, db.Put("chat", id, chat)
	})
	handle("DELETE /api/chats/{id}", func(r *http.Request) (any, error) { return nil, db.Delete("chat", r.PathValue("id")) })
	handle("GET /api/stats", func(*http.Request) (any, error) { return db.Stats() })
	handle("GET /api/logs/{id}", func(r *http.Request) (any, error) {
		logs, err := db.Logs(r.PathValue("id"))
		return map[string]string{"logs": logs}, err
	})
	handle("GET /api/templates", func(*http.Request) (any, error) { return catalog.List(db) })
	handle("POST /api/templates/refresh", func(r *http.Request) (any, error) {
		if err := catalog.Refresh(r.Context(), db); err != nil {
			return nil, err
		}
		return catalog.List(db)
	})
	handle("PUT /api/templates/{id}", func(r *http.Request) (any, error) {
		var t catalog.Template
		if err := readJSONBody(r, &t, false); err != nil {
			return nil, err
		}
		t.ID = r.PathValue("id")
		t.Builtin = false
		if _, err := a.templateSecrets(t); err != nil {
			return nil, err
		}
		if err := t.Validate(); err != nil {
			return nil, err
		}
		entries, err := catalog.List(db)
		if err != nil {
			return nil, err
		}
		for _, item := range entries {
			if item.ID == t.ID && item.Builtin {
				return nil, errors.New("请另存为自己的模板")
			}
		}
		return t, db.Put("template", t.ID, t)
	})
	handle("DELETE /api/templates/{id}", func(r *http.Request) (any, error) {
		id := r.PathValue("id")
		if err := db.Delete("template", id); err != nil {
			return nil, err
		}
		return nil, db.Delete("favorite", id)
	})
	handle("PUT /api/templates/{id}/favorite", func(r *http.Request) (any, error) {
		var data struct {
			Favorite bool `json:"favorite"`
		}
		if err := readJSONBody(r, &data, false); err != nil {
			return nil, err
		}
		return data, db.Put("favorite", r.PathValue("id"), data.Favorite)
	})
	handle("POST /api/deploy", a.deploy)
}

func (a *StudioApp) deploy(r *http.Request) (any, error) {
	var body struct {
		Template    catalog.Template `json:"template"`
		AccountID   string           `json:"accountId"`
		SessionName string           `json:"sessionName"`
	}
	if err := readJSONBody(r, &body, false); err != nil {
		return nil, err
	}
	return a.deployTemplate(r.Context(), body.Template, body.AccountID, body.SessionName)
}

func (a *StudioApp) deployTemplate(ctx context.Context, t catalog.Template, accountID, sessionName string) (types.PluginRun, error) {
	secrets, err := a.templateSecrets(t)
	if err != nil {
		return types.PluginRun{}, err
	}
	if (t.PluginID == "llama-cpp" || t.PluginID == "vllm") && secrets["api_key"] != nil {
		return types.PluginRun{}, errors.New("请在「API 密钥」页为网关创建密钥")
	}
	if err := t.Validate(); err != nil {
		return types.PluginRun{}, err
	}
	if t.Gated {
		if err := t.CheckAccess(ctx, a.Backend.GetOptionalSecret("hf_token")); err != nil {
			return types.PluginRun{}, err
		}
	}
	if t.Repo != "" {
		t.Inputs["repo"] = t.Repo
	}
	if t.Revision != "" {
		t.Inputs["revision"] = t.Revision
	}
	t.Inputs["alias"] = t.Alias
	if len(t.Workflow) > 0 && string(t.Workflow) != "null" {
		t.Inputs["workflow_json"] = string(t.Workflow)
	}
	if len(t.EditWorkflow) > 0 && string(t.EditWorkflow) != "null" {
		t.Inputs["edit_workflow_json"] = string(t.EditWorkflow)
	}
	for key, value := range secrets {
		t.Inputs[key] = value
	}
	forward := a.config().Transport != "task"
	attempts := 1
	run, err := a.Backend.StartRun(types.RunStartRequest{
		TemplateName: t.Name,
		PluginID:     t.PluginID, Inputs: t.Inputs, SessionName: sessionName, AccountID: accountID,
		Provision: &types.ProvisionPatch{Accelerator: &t.GPU, MaxAttempts: &attempts}, AutoForwardLocal: &forward,
		FallbackDownload: t.FallbackDownload,
	})
	if err != nil {
		return types.PluginRun{}, err
	}
	t.Inputs = run.Inputs
	if err := a.db.Put("run", run.RunID, t); err != nil {
		_, cancelErr := a.Backend.CancelRun(run.RunID)
		return types.PluginRun{}, errors.Join(err, cancelErr)
	}
	return run, nil
}
