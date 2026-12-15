package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/echohuhu/colab-studio/internal/cli"
	"github.com/echohuhu/colab-studio/internal/host"
	"github.com/echohuhu/colab-studio/internal/settings"
	"github.com/echohuhu/colab-studio/internal/types"
)

type colabClient interface {
	RunAccountHelper(string, []string, string, any) error
	QueryAPICapabilities([]string) ([]cli.APICapabilityRow, error)
	ListSessions(string, string) ([]cli.ParsedCliSession, error)
	NewSession(string, types.Accelerator, bool, string, string) error
	StopSession(string, string, string) error
	ExecPython(string, string, string, string, map[string]string, int) (host.CommandResult, error)
	ExecPythonContext(context.Context, string, string, string, string, map[string]string, int) (host.CommandResult, error)
	MountDrive(string, string, cli.RunColabOptions) (string, error)
	PendingDrive(string) (string, bool)
	FinishDrive(string, bool) error
	TransferFile(string, string, string, bool, cli.RunColabOptions) error
	RemoveTempFile(string, string, cli.RunColabOptions)
}

var errDeploying = errors.New("已有部署任务进行中，请等待完成或先取消")

// A local CLI entry can also be imported. Only our own allocation creates a
// record. Never transfer its budget or pending stop to a new VM of the same name.
type runtimeRecord struct {
	CurrentRun   string `json:"currentRun,omitempty"`
	discovered   bool
	AccountID    string    `json:"accountId"`
	Endpoint     string    `json:"endpoint"`
	Name         string    `json:"name"`
	StartedAt    time.Time `json:"startedAt"`
	StartBalance *float64  `json:"startBalance,omitempty"`
	TrialBudget  float64   `json:"trialBudgetCu,omitempty"`
	AwaitDrive   bool      `json:"awaitDrive,omitempty"`
	Rate         float64   `json:"rate"`
	SampledAt    time.Time `json:"sampledAt"`
	RateEstimate float64   `json:"rateEstimate"`
	Spent        float64   `json:"spent"`
	StopReason   string    `json:"stopReason,omitempty"`
	StopError    string    `json:"stopError,omitempty"`
	DeployingRun string    `json:"deployingRun,omitempty"`
}

func runtimeKey(account, endpoint string) string { return account + ":" + endpoint }

func (b *RealBackend) runtimePath() string {
	return filepath.Join(b.Host.DataDir, "runtimes.json")
}

func (b *RealBackend) loadRuntimes() {
	b.runtimes = make(map[string]*runtimeRecord)
	raw, err := os.ReadFile(b.runtimePath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var records map[string]*runtimeRecord
	if err == nil {
		err = json.Unmarshal(raw, &records)
	}
	for key, rec := range records {
		if rec == nil || rec.AccountID == "" || rec.Endpoint == "" || key != runtimeKey(rec.AccountID, rec.Endpoint) {
			err = errors.New("实例记录缺少账号或实例地址")
			break
		}
	}
	if err != nil || records == nil {
		b.registryErr = fmt.Errorf("无法读取实例归属记录 %s (%v)", b.runtimePath(), err)
		b.releaseAlerts = []string{b.registryErr.Error()}
		b.evaluateCostGuardsLocked()
		return
	}
	b.runtimes = records
}

func (b *RealBackend) saveRuntimes() error {
	if b.registryErr != nil {
		return b.registryErr
	}
	err := settings.WriteJSONAtomic(b.runtimePath(), b.runtimes)
	var alerts []string
	if err != nil {
		alerts = append(alerts, "无法保存实例归属和释放记录，请检查数据目录。"+err.Error())
	}
	for _, rec := range b.runtimes {
		if rec.StopReason != "" {
			alerts = append(alerts, fmt.Sprintf("会话 %s (%s) %s，释放待重试，可能仍在计费。%s", rec.Name, rec.Endpoint, rec.StopReason, rec.StopError))
		}
	}
	b.mu.Lock()
	b.releaseAlerts = alerts
	b.evaluateCostGuardsLocked()
	b.mu.Unlock()
	return err
}

func liveRun(state string) bool {
	return state == "starting" || state == "running" || state == "ready"
}

func (b *RealBackend) finishRunLocked(run *types.PluginRun, state, msg string) {
	if cancel := b.runPollCancels[run.RunID]; cancel != nil {
		cancel()
		delete(b.runPollCancels, run.RunID)
	}
	delete(b.runSecrets, run.RunID)
	delete(b.runLogOffsets, run.RunID)
	run.State = state
	run.Message = msg
	run.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
}

func (b *RealBackend) reconcileRuntimes(confirmed map[string]bool, sessions []types.SessionInfo) {
	active := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		active[runtimeKey(s.AccountID, s.Endpoint)] = true
	}
	changed := false
	for key, rec := range b.runtimes {
		if confirmed[rec.AccountID] && !active[key] {
			delete(b.runtimes, key)
			changed = true
		}
	}
	if changed {
		b.saveRuntimes()
	}
}

// A timeout can happen after the CLI has saved the new session. Resume only
// with that exact binding. An unbound assignment may belong to another client.
func (b *RealBackend) reconcileAllocation(accountID, name, endpoint string, failure *cli.ColabCliError) error {
	if !b.syncSessionsFromAccounts()[accountID] {
		return fmt.Errorf("%w。自动同步失败，请先同步运行实例，确认分配结果后再重试。", failure)
	}
	var hasSessions, bound bool
	b.mu.Lock()
	b.evaluateCostGuardsLocked()
	for _, session := range b.sessions {
		if session.AccountID != accountID {
			continue
		}
		hasSessions = true
		if endpoint != "" && session.Endpoint == endpoint && session.Name == name && !session.IsOrphan {
			bound = true
			break
		}
	}
	b.mu.Unlock()
	b.emitState()
	if failure.Kind == cli.ErrAllocationTimeout && bound && configuredEndpoint(b.sessionConfigFor(accountID), name) == endpoint {
		return nil
	}
	if hasSessions {
		return fmt.Errorf("%w。该账号有运行中的实例，请在「运行实例」中确认后再重试。", failure)
	}
	return fmt.Errorf("%w。已自动同步，该账号当前没有运行实例，可稍后重试。", failure)
}

// The balance delta and integrated hourly rate measure the same account-wide
// usage. Take the larger estimate without adding them or counting a top-up twice.
func (rec *runtimeRecord) sample(now time.Time, usage *types.UsageSummary) {
	if usage != nil {
		if rec.StartBalance == nil {
			baseline := usage.Balance
			rec.StartBalance = &baseline
		}
		rec.Spent = math.Max(rec.Spent, *rec.StartBalance-usage.Balance)
	}
	rate := rec.Rate
	if usage != nil && rate == 0 {
		rate = usage.Rate
	}
	if now.After(rec.SampledAt) {
		rec.RateEstimate += math.Max(0, rate) * now.Sub(rec.SampledAt).Hours()
		rec.SampledAt = now
	}
	rec.Spent = math.Max(rec.Spent, rec.RateEstimate)
	if usage != nil {
		rec.Rate = usage.Rate
	}
}

func (b *RealBackend) monitorRuntimes() {
	if len(b.runtimes) == 0 {
		return
	}
	now := time.Now().UTC()
	b.mu.Lock()
	for _, rec := range b.runtimes {
		var usage *types.UsageSummary
		for _, account := range b.accounts {
			if account.ID == rec.AccountID && account.Error == "" {
				usage = account.Usage
			}
		}
		rec.sample(now, usage)
		for i := range b.sessions {
			s := &b.sessions[i]
			if s.AccountID == rec.AccountID && s.Endpoint == rec.Endpoint {
				spent := rec.Spent
				s.SpendEstimateCu = &spent
			}
		}
		if rec.TrialBudget > 0 && rec.Spent >= rec.TrialBudget && rec.StopReason == "" {
			rec.StopReason = fmt.Sprintf("账号预估消耗 %.3f CU 达到验证预算 %.3f CU", rec.Spent, rec.TrialBudget)
		}
	}
	b.mu.Unlock()
	b.saveRuntimes()
	for _, rec := range b.runtimes {
		if rec.StopReason != "" {
			_ = b.releaseRuntime(rec.AccountID, rec.Endpoint, rec.StopReason)
		}
	}
}

// Unassign by immutable endpoint, even when the user switched accounts or
// another CLI process replaced the session name. A failed call keeps ownership.
func (b *RealBackend) releaseRuntime(account, endpoint, reason string) error {
	key := runtimeKey(account, endpoint)
	rec := b.runtimes[key]
	if rec != nil {
		rec.StopReason = reason
		b.saveRuntimes()
	}
	var result struct {
		OK    bool             `json:"ok"`
		Error *cli.HelperError `json:"error"`
	}
	err := b.cli.RunAccountHelper("unassign", []string{account, endpoint}, "", &result)
	if err == nil && !result.OK {
		if result.Error == nil {
			err = errors.New("未确认实例已释放")
		} else if result.Error.Kind != "session_gone" {
			err = fmt.Errorf("实例释放失败，%s", result.Error.Detail)
		}
	}
	if err != nil {
		if rec != nil {
			rec.StopError = err.Error()
			b.saveRuntimes()
		}
		b.emitState()
		return fmt.Errorf("无法释放 %s，%w", endpoint, err)
	}
	delete(b.runtimes, key)
	b.mu.Lock()
	if rec != nil && rec.TrialBudget > 0 && rec.Spent >= rec.TrialBudget {
		b.lastBudgetAlert = fmt.Sprintf("会话 %s 已按验证预算释放，账号预估消耗 %.3f CU。实际扣费以 Colab 结算为准。", rec.Name, rec.Spent)
	}
	var name string
	b.sessions = slices.DeleteFunc(b.sessions, func(s types.SessionInfo) bool {
		if s.AccountID == account && s.Endpoint == endpoint {
			if !s.IsOrphan {
				name = s.Name
			}
			return true
		}
		return false
	})
	if name != "" {
		delete(b.mcpRuntimeIDBySession, name)
		for _, run := range b.runs {
			if run.AccountID == account && run.SessionName == name && liveRun(run.State) {
				b.finishRunLocked(run, "cancelled", reason+"，实例已释放")
			}
		}
	}
	b.mu.Unlock()
	if name != "" {
		b.detachTunnels(account, name)
	}
	if rec != nil {
		b.saveRuntimes()
	}
	b.emitState()
	return nil
}

func (b *RealBackend) detachTunnels(account, name string) {
	b.mu.Lock()
	var stale []*tunnelEntry
	for id, tunnel := range b.localTunnels {
		tunnel.mu.Lock()
		match := tunnel.info.SessionName == name && tunnel.info.AccountID == account
		tunnel.mu.Unlock()
		if match {
			stale = append(stale, tunnel)
			delete(b.localTunnels, id)
		}
	}
	b.syncEndpointTunnelURLsLocked()
	b.mu.Unlock()
	for _, tunnel := range stale {
		tunnel.kill()
	}
}

func (b *RealBackend) StopSession(sessionName, endpoint, accountID string) (types.AppStateSnapshot, error) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	snap := b.GetStateSnapshot()
	if accountID == "" && snap.ActiveAccountID != nil {
		accountID = *snap.ActiveAccountID
	}
	if sessionName != "" && sessionName != "?" {
		var matched string
		for _, session := range snap.Sessions {
			if session.AccountID == accountID && session.Name == sessionName {
				matched = session.Endpoint
			}
		}
		if matched == "" || (endpoint != "" && matched != endpoint) {
			return snap, errors.New("会话名称和实例地址不匹配，请刷新后重试")
		}
		endpoint = matched
	}
	if accountID == "" || endpoint == "" {
		return snap, errors.New("请指定要释放的账号和会话或实例地址")
	}
	if err := b.releaseRuntime(accountID, endpoint, "手动停止"); err != nil {
		return b.GetStateSnapshot(), err
	}
	return b.refreshUsage(), nil
}

func configuredEndpoint(cfgPath, name string) string {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return ""
	}
	var sessions map[string]struct {
		Endpoint string `json:"endpoint"`
	}
	if json.Unmarshal(raw, &sessions) != nil {
		return ""
	}
	return sessions[name].Endpoint
}
