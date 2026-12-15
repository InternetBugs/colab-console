package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/echohuhu/colab-studio/internal/backend"
	"github.com/echohuhu/colab-studio/internal/console"
	"github.com/echohuhu/colab-studio/internal/types"
)

var amountPattern = regexp.MustCompile(`\d+(\.\d+)? CU`)

func (a *StudioApp) observe(ctx context.Context, events backend.StateListener) {
	prune := time.NewTicker(time.Hour)
	defer prune.Stop()
	_ = a.db.Prune()
	previous := map[string]bool{}
	outbox := make(chan string, 64)
	a.workers.Add(1)
	go func() {
		defer a.workers.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-outbox:
				a.deliver(ctx, message)
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-prune.C:
			_ = a.db.Prune()
			p := a.config()
			a.images.SetLimits(p.Concurrency, p.RetentionDays)
		case snap := <-events:
			current := map[string]bool{}
			notify := func(id, message string) {
				current[id] = true
				if previous[id] {
					return
				}
				if err := a.db.Notify(message); err != nil {
					log.Print(err)
				}
				select {
				case outbox <- message:
				default:
				}
			}
			for _, acc := range snap.Accounts {
				if u := acc.Usage; u != nil && u.Error == "" {
					if err := a.db.RecordBalance(acc.ID, u.FetchedAt, u.Balance); err != nil {
						log.Print(err)
					}
				}
			}
			for _, message := range snap.CostGuardAlerts {
				notify(amountPattern.ReplaceAllString(message, "CU"), message)
			}
			sessions := map[string]types.SessionInfo{}
			for _, session := range snap.Sessions {
				sessions[session.Name] = session
			}
			for _, run := range snap.Runs {
				a.record(run, sessions[run.SessionName])
				state := map[string]string{"ready": "模型已就绪", "failed": "部署失败", "lost": "实例连接丢失", "cancelled": "模型已停止", "stopped": "模型已停止"}[run.State]
				if run.State == "cancelled" && run.Message != "" {
					state = run.Message
				}
				if state != "" {
					message := state + " · " + modelName(run)
					if run.SessionName != "" {
						message += " · " + run.SessionName
					}
					notify(run.RunID+run.State, message)
				}
			}
			previous = current
		}
	}
}

func (a *StudioApp) record(run types.PluginRun, session types.SessionInfo) {
	started, err := time.Parse(time.RFC3339Nano, run.StartedAt)
	if err != nil || time.Since(started) > 30*24*time.Hour {
		return
	}
	d := console.Deployment{ID: run.RunID, Model: modelName(run), GPU: string(session.Accelerator),
		State: run.State, Started: started.Unix(), Message: run.Message, Logs: strings.Join(run.Logs, "\n")}
	if session.SpendEstimateCu != nil {
		d.CU = *session.SpendEstimateCu
	}
	if run.State == "ready" {
		d.VRAM = session.VramUsedMib
		if updated, err := time.Parse(time.RFC3339Nano, run.UpdatedAt); err == nil && !run.Reattached {
			d.LoadMS = max(0, updated.Sub(started).Milliseconds())
		}
	}
	if err := a.db.Record(d); err != nil {
		log.Print(err)
	}
}

func (a *StudioApp) deliver(ctx context.Context, message string) {
	p := a.config()
	send := func(endpoint string, payload any) {
		data, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(data))
		if err != nil || req.URL.Scheme != "https" || req.URL.Hostname() == "" {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(req)
		if err == nil {
			res.Body.Close()
			if res.StatusCode/100 == 2 {
				return
			}
		}
		_ = a.db.Notify("外部通知发送失败，请检查通知设置")
	}
	if p.TelegramChat != "" {
		if token := a.Backend.GetOptionalSecret("telegram_token"); token != "" {
			send("https://api.telegram.org/bot"+token+"/sendMessage", map[string]string{"chat_id": p.TelegramChat, "text": message})
		}
	}
	if p.Webhook {
		send(a.Backend.GetOptionalSecret("webhook_url"), map[string]string{"message": message})
	}
}
