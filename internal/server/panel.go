package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/echohuhu/colab-studio/internal/catalog"
	"github.com/echohuhu/colab-studio/internal/types"
)

// The browser snapshot also contains pending sign-in links, proxy settings,
// plugin inputs and logs. Scripts only need the operational fields.
func panelRun(run types.PluginRun) map[string]any {
	return map[string]any{
		"runId": run.RunID, "model": modelName(run), "pluginId": run.PluginID,
		"sessionName": run.SessionName, "accountId": run.AccountID,
		"state": run.State, "stage": run.Stage, "progress": run.Progress,
		"startedAt": run.StartedAt, "updatedAt": run.UpdatedAt,
	}
}

func panelState(s types.AppStateSnapshot) map[string]any {
	runs := make([]map[string]any, 0, len(s.Runs))
	for _, run := range s.Runs {
		runs = append(runs, panelRun(run))
	}
	return map[string]any{
		"activeAccountId": s.ActiveAccountID, "accounts": s.Accounts,
		"sessions": s.Sessions, "runs": runs, "lastSyncedAt": s.LastSyncedAt,
		"costGuardAlerts": s.CostGuardAlerts, "trialBudgetCu": s.Settings.TrialBudgetCu,
		"defaultIdleStopMinutes": s.Settings.DefaultIdleStopMinutes,
	}
}

// Misspelled options such as session_name must not turn a request to reuse
// a specific session into a request for a new, billable one.
func readPanelBody(r *http.Request, dst any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("请提交单个 JSON 对象")
	}
	return nil
}

// Keep the Bearer API independent of the browser mux. New browser routes
// require an explicit decision before they become accessible with a key.
func (a *StudioApp) panelAPI() http.Handler {
	mux := http.NewServeMux()
	handle := jsonRoutes(mux)
	b := a.Backend
	handle("GET /v1/console/state", func(*http.Request) (any, error) {
		return panelState(b.GetStateSnapshot()), nil
	})
	handle("GET /v1/console/accounts", func(*http.Request) (any, error) {
		return b.GetStateSnapshot().Accounts, nil
	})
	handle("GET /v1/console/sessions", func(*http.Request) (any, error) {
		return b.GetStateSnapshot().Sessions, nil
	})
	handle("GET /v1/console/stats", func(*http.Request) (any, error) {
		return a.db.Stats()
	})
	handle("GET /v1/console/templates", func(*http.Request) (any, error) {
		templates, err := catalog.List(a.db)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(templates))
		for _, t := range templates {
			items = append(items, map[string]any{
				"id": t.ID, "name": t.Name, "alias": t.Alias, "gpu": t.GPU,
				"pluginId": t.PluginID, "gated": t.Gated, "builtin": t.Builtin, "sizeGB": t.SizeGB,
			})
		}
		return items, nil
	})
	mux.HandleFunc("GET /v1/console/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		for _, run := range b.GetStateSnapshot().Runs {
			if run.RunID == r.PathValue("id") {
				jsonResponse(w, 200, panelRun(run))
				return
			}
		}
		jsonErr(w, 404, errors.New("未找到部署任务"))
	})
	handle("POST /v1/console/sync", func(*http.Request) (any, error) {
		return panelState(b.SyncAll()), nil
	})
	handle("POST /v1/console/accounts/{id}/use", func(r *http.Request) (any, error) {
		snap, err := b.UseAccount(r.PathValue("id"))
		return panelState(snap), err
	})
	handle("POST /v1/console/sessions", func(r *http.Request) (any, error) {
		spec := types.ProvisionSpec{MaxAttempts: 1}
		if err := readPanelBody(r, &spec); err != nil {
			return nil, err
		}
		if !spec.Accelerator.Valid() || spec.MaxAttempts < 1 || spec.MaxAttempts > 10 ||
			spec.MinVramMib < 0 || spec.AutoStopMinutes < 0 || spec.IdleStopMinutes < 0 {
			return nil, errors.New("请检查计算设备、申请次数、显存和时间设置")
		}
		return b.ProvisionSession(spec)
	})
	handle("POST /v1/console/sessions/stop", func(r *http.Request) (any, error) {
		var body struct {
			SessionName string `json:"sessionName"`
			AccountID   string `json:"accountId"`
			Endpoint    string `json:"endpoint"`
		}
		if err := readPanelBody(r, &body); err != nil {
			return nil, err
		}
		if strings.TrimSpace(body.SessionName) == "" || body.SessionName == "?" {
			return nil, errors.New("需要提供有效的 sessionName")
		}
		snap, err := b.StopSession(body.SessionName, body.Endpoint, body.AccountID)
		return panelState(snap), err
	})
	handle("POST /v1/console/sessions/reattach", func(r *http.Request) (any, error) {
		var body struct {
			SessionName string `json:"sessionName"`
		}
		if err := readPanelBody(r, &body); err != nil {
			return nil, err
		}
		return panelState(b.ReattachSessions(body.SessionName)), nil
	})
	handle("POST /v1/console/sessions/{name}/cancel-provision", func(r *http.Request) (any, error) {
		b.CancelProvision(r.PathValue("name"))
		return nil, nil
	})
	handle("POST /v1/console/deploy", a.panelDeploy)
	handle("POST /v1/console/runs/{id}/cancel", func(r *http.Request) (any, error) {
		snap, err := b.CancelRun(r.PathValue("id"))
		return panelState(snap), err
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		jsonErr(w, 404, errors.New("面板接口不存在"))
	})
	return mux
}

func (a *StudioApp) panelDeploy(r *http.Request) (any, error) {
	var body struct {
		TemplateID  string `json:"templateId"`
		AccountID   string `json:"accountId"`
		SessionName string `json:"sessionName"`
	}
	if err := readPanelBody(r, &body); err != nil {
		return nil, err
	}
	templates, err := catalog.List(a.db)
	if err != nil {
		return nil, err
	}
	for _, t := range templates {
		if t.ID == body.TemplateID {
			run, err := a.deployTemplate(r.Context(), t, body.AccountID, body.SessionName)
			return panelRun(run), err
		}
	}
	return nil, errors.New("请从 GET /v1/console/templates 选择有效的 templateId")
}
