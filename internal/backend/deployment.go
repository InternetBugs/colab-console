package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/echohuhu/colab-studio/internal/types"
)

// SetBusy counts overlapping gateway requests. One heartbeat loop per active
// session covers long streams even if the gateway receives no further traffic.
func (b *RealBackend) SetBusy(session string, busy bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !busy {
		if b.busy[session] > 1 {
			b.busy[session]--
		} else {
			delete(b.busy, session)
		}
		return
	}
	if b.disposed {
		return
	}
	b.busy[session]++
	if b.heartbeat[session] {
		return
	}
	for _, s := range b.sessions {
		if s.Name == session && !s.IsOrphan && s.ManagedByApp && b.activeAccountID != nil && s.AccountID == *b.activeAccountID {
			b.heartbeat[session] = true
			go b.sendHeartbeats(s)
			break
		}
	}
}

func (b *RealBackend) sendHeartbeats(session types.SessionInfo) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		b.lifecycleMu.Lock()
		b.mu.Lock()
		current := !b.disposed && b.activeAccountID != nil && *b.activeAccountID == session.AccountID && b.runtimes[runtimeKey(session.AccountID, session.Endpoint)] != nil
		last := !current || b.busy[session.Name] == 0
		if last {
			delete(b.heartbeat, session.Name)
		}
		b.mu.Unlock()
		if current && configuredEndpoint(b.sessionConfigFor(session.AccountID), session.Name) == session.Endpoint {
			_, _ = b.ExecuteCodeOnSession(session.Name, `from pathlib import Path
Path("/root/.colab-studio/heartbeat").touch()`, 10)
		}
		b.lifecycleMu.Unlock()
		if last {
			return
		}
		select {
		case <-ticker.C:
		case <-b.done:
			return
		}
	}
}

func (b *RealBackend) checkDeployment() error {
	if b.registryErr != nil {
		return b.registryErr
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.disposed {
		return errors.New("控制台已关闭")
	}
	if b.pendingAdd != nil {
		return errors.New("请先完成账号授权")
	}
	for _, run := range b.runs {
		if run.State == "running" || run.State == "starting" {
			return errDeploying
		}
	}
	for _, rec := range b.runtimes {
		if rec.StopReason != "" {
			return errors.New("上次释放尚未成功，请同步重试")
		}
		if rec.DeployingRun != "" {
			return errDeploying
		}
	}
	return nil
}

func matchesHardware(session types.SessionInfo, spec types.ProvisionSpec) bool {
	return (spec.Accelerator == "" || spec.Accelerator == session.Accelerator) &&
		(!spec.HighMem || session.Shape == types.ShapeHighRAM) && session.VramTotalMib >= spec.MinVramMib
}

var errDeploymentCancelled = errors.New("部署已取消")

// Preparation holds lifecycleMu while the CLI works. Use mu for cancellation
// so the request can be acknowledged before a remote allocation finishes.
func (b *RealBackend) preparationStep(run *types.PluginRun, message string) error {
	b.mu.Lock()
	if run.State == "cancelling" {
		b.mu.Unlock()
		return errDeploymentCancelled
	}
	run.Message = message
	run.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	b.mu.Unlock()
	b.emitState()
	return nil
}

func (b *RealBackend) prepareSession(run *types.PluginRun, req types.RunStartRequest, spec types.ProvisionSpec, inputs map[string]any, needsSource bool) (types.SessionInfo, error) {
	sess, created, err := b.sessionForRun(run, req, spec)
	if err != nil {
		return sess, err
	}
	rec := b.runtimes[runtimeKey(sess.AccountID, sess.Endpoint)]
	if rec != nil && rec.AwaitDrive {
		created = true
		rec.AwaitDrive = false
	}
	b.mu.Lock()
	run.SessionName = sess.Name
	run.AutoCreatedSession = created
	b.mu.Unlock()
	if needsSource || inputs["drive_cache"] == true {
		if err = b.preparationStep(run, "正在挂载 Google Drive"); err == nil {
			err = b.EnsureDrive(sess.Name)
			if err != nil && req.FallbackDownload && !needsSource {
				inputs["drive_cache"] = false
				b.mu.Lock()
				run.Inputs["drive_cache"] = false
				b.mu.Unlock()
				err = nil
			}
		}
	}

	// Hand cancellation over to the normal worker stop path atomically.
	b.mu.Lock()
	if run.State == "cancelling" {
		err = errDeploymentCancelled
	} else if err == nil {
		run.State = "starting"
		run.Message = "正在向 Colab 实例下发运行脚本"
		run.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	b.mu.Unlock()
	if err != nil {
		if created && rec != nil {
			if errors.Is(err, driveRequired) {
				rec.AwaitDrive = true
				if saveErr := b.saveRuntimes(); saveErr == nil {
					return sess, fmt.Errorf("实例 %s 正在等待 Drive 授权，仍在计费。%w", sess.Name, err)
				} else {
					err = errors.Join(err, saveErr)
				}
			}
			if releaseErr := b.releaseRuntime(sess.AccountID, sess.Endpoint, "部署准备中止"); releaseErr != nil {
				err = errors.Join(err, releaseErr)
			}
		}
		return sess, err
	}
	if rec != nil {
		rec.CurrentRun = run.RunID
		if created {
			rec.DeployingRun = run.RunID
		}
		if err := b.saveRuntimes(); err != nil {
			rec.CurrentRun = ""
			if created {
				err = errors.Join(err, b.releaseRuntime(sess.AccountID, sess.Endpoint, "部署记录写入失败"))
			}
			return sess, err
		}
	}
	return sess, nil
}

func (b *RealBackend) sessionForRun(run *types.PluginRun, req types.RunStartRequest, spec types.ProvisionSpec) (types.SessionInfo, bool, error) {
	var empty types.SessionInfo
	snap := b.GetStateSnapshot()
	if snap.ActiveAccountID == nil || *snap.ActiveAccountID != spec.AccountID {
		for _, run := range snap.Runs {
			if liveRun(run.State) {
				return empty, false, errors.New("切换账号部署前请先停止当前模型")
			}
		}
		if err := b.preparationStep(run, "正在切换部署账号"); err != nil {
			return empty, false, err
		}
		if _, err := b.useAccount(spec.AccountID); err != nil {
			return empty, false, err
		}
	}
	// Refresh bindings even when startup sync is still pending. A failed list
	// is not evidence that the previous model is gone.
	if !b.syncSessionsFromAccounts()[spec.AccountID] {
		return empty, false, errors.New("无法确认账号的现有实例，请稍后重试")
	}
	snap = b.GetStateSnapshot()
	for _, r := range b.runtimes {
		if r.AccountID != spec.AccountID {
			return empty, false, errors.New("其他账号仍有应用实例，请先切回原账号停止模型")
		}
	}
	for _, s := range snap.Sessions {
		if s.AccountID != spec.AccountID {
			continue
		}
		rec := b.runtimes[runtimeKey(s.AccountID, s.Endpoint)]
		if rec != nil && s.IsOrphan {
			return empty, false, errors.New("应用实例缺少可验证的会话绑定，请先手动处理")
		}
		if (rec != nil && !rec.discovered && s.Watchdog == nil) || (s.Name == req.SessionName && s.VramTotalMib == 0) {
			b.reattachSessions(s.Name)
			if rec != nil && !rec.discovered {
				return empty, false, errors.New("无法确认旧模型状态，请重试连接")
			}
		}
	}
	if err := b.checkDeployment(); err != nil {
		return empty, false, err
	}
	snap = b.GetStateSnapshot()
	var target, replace types.SessionInfo
	for _, s := range snap.Sessions {
		if s.AccountID != spec.AccountID || s.IsOrphan {
			continue
		}
		if req.SessionName != "" {
			if s.Name != req.SessionName {
				continue
			}
			// A manually selected VM overrides the plugin's preferred accelerator.
			if req.Provision == nil || req.Provision.Accelerator == nil {
				spec.Accelerator = ""
			}
			if !matchesHardware(s, spec) {
				return empty, false, errors.New("指定实例的硬件不符合部署要求")
			}
			target = s
			break
		}
		if !s.ManagedByApp {
			continue
		}
		if matchesHardware(s, spec) {
			target = s
			break
		}
		replace = s
	}
	if req.SessionName != "" && target.Endpoint == "" {
		return empty, false, fmt.Errorf("未找到会话 %q", req.SessionName)
	}
	for _, previous := range snap.Runs {
		if previous.State != "ready" {
			continue
		}
		if previous.AccountID != spec.AccountID {
			return empty, false, errors.New("请先在原账号停止模型")
		}
		if err := b.preparationStep(run, "正在停止原模型"); err != nil {
			return empty, false, err
		}
		if err := b.stopModel(previous); err != nil {
			return empty, false, err
		}
	}
	for _, rec := range b.runtimes {
		if rec.CurrentRun == "" {
			continue
		}
		// A worker may have died and left detached model children behind.
		previous := types.PluginRun{RunID: rec.CurrentRun, SessionName: rec.Name, AccountID: rec.AccountID}
		if err := b.preparationStep(run, "正在清理原模型进程"); err != nil {
			return empty, false, err
		}
		if err := b.stopModel(previous); err != nil {
			return empty, false, err
		}
	}
	if target.Endpoint != "" {
		if configuredEndpoint(b.sessionConfigFor(target.AccountID), target.Name) != target.Endpoint {
			return empty, false, errors.New("实例地址已改变，请刷新后重试")
		}
		return target, false, nil
	}
	if replace.Endpoint != "" {
		if err := b.preparationStep(run, "正在更换实例"); err != nil {
			return empty, false, err
		}
		if err := b.releaseRuntime(replace.AccountID, replace.Endpoint, "更换硬件"); err != nil {
			return empty, false, err
		}
	}
	if err := b.preparationStep(run, fmt.Sprintf("正在申请 %s 实例", spec.Accelerator)); err != nil {
		return empty, false, err
	}
	created, err := b.provisionSession(spec, run)
	return created, err == nil, err
}

// Workers can start their own process groups. Match the inherited run tag,
// including detached children, before signalling. Never signal a recycled PID.
const stopModelCode = `
import json, os, signal, time
from pathlib import Path
run_id = %s
run_dir = Path("/root/.colab-studio/runs") / run_id
meta_path = run_dir / "meta.json"
meta = json.loads(meta_path.read_text()) if meta_path.exists() else {"runId":run_id}
if meta.get("runId") != run_id:
    raise RuntimeError("run metadata mismatch")
pid_file = Path("/content/.colab-console-model.pid")
worker = int(meta["pid"]) if meta.get("pid") else None
model = int(pid_file.read_text().strip()) if pid_file.exists() else None
tag = ("PLUGIN_RUN_ID=" + run_id).encode()
def live(pid):
    try:
        return Path(f"/proc/{pid}/stat").read_text().rsplit(")",1)[1].split()[0] not in ("Z", "X")
    except (FileNotFoundError, ProcessLookupError, PermissionError):
        return False
def owned(pid):
    if pid <= 1 or pid == os.getpid() or not live(pid):
        return False
    try:
        return tag in Path(f"/proc/{pid}/environ").read_bytes().split(b"\0")
    except (FileNotFoundError, PermissionError, ProcessLookupError):
        return False
for pid in (worker, model):
    if pid is not None and not owned(pid) and live(pid):
        raise RuntimeError("cannot verify model PID ownership")
def members():
    return [int(p) for p in os.listdir("/proc") if p.isdigit() and owned(int(p))]
for sig, timeout in ((signal.SIGTERM, 8), (signal.SIGKILL, 4)):
    for pid in members():
        try:
            if owned(pid):
                os.kill(pid, sig)
        except ProcessLookupError:
            pass
    deadline = time.monotonic() + timeout
    while members() and time.monotonic() < deadline:
        time.sleep(0.2)
    if not members():
        break
if members() or (worker and live(worker)) or (model and live(model)):
    raise RuntimeError("model did not stop")
if pid_file.exists() and int(pid_file.read_text().strip()) == model:
    pid_file.unlink(missing_ok=True)
meta["stopped"] = True
if meta_path.exists():
    tmp = run_dir / "meta.tmp"
    tmp.write_text(json.dumps(meta))
    os.replace(tmp, meta_path)
print("__CST_JSON__ " + json.dumps({"stopped": True}))
`

func (b *RealBackend) stopModel(run types.PluginRun) error {
	b.mu.RLock()
	active := b.activeAccountID != nil && *b.activeAccountID == run.AccountID
	busy := b.busy[run.SessionName] > 0
	b.mu.RUnlock()
	if !active {
		return errors.New("请先切换到模型所属账号")
	}
	if busy {
		return errors.New("模型仍有请求在处理，请稍后再切换")
	}
	id, _ := json.Marshal(run.RunID)
	res, err := b.ExecuteCodeOnSession(run.SessionName, fmt.Sprintf(stopModelCode, id), 25)
	if err != nil {
		return fmt.Errorf("停止旧模型失败，%w", err)
	}
	line, ok := firstMarkerLine(res.Stdout)
	var result struct {
		Stopped bool `json:"stopped"`
	}
	if !ok || res.ExitCode != 0 || json.Unmarshal([]byte(line), &result) != nil || !result.Stopped {
		return errors.New("无法确认旧模型进程已退出，已中止切换")
	}
	b.mu.Lock()
	if current := b.runs[run.RunID]; current != nil && liveRun(current.State) {
		message := "模型已停止"
		if current.State != "ready" {
			message = "部署已取消，已保留原实例"
		}
		b.finishRunLocked(current, "cancelled", message)
	}
	b.mu.Unlock()
	for _, rec := range b.runtimes {
		if rec.CurrentRun == run.RunID && rec.AccountID == run.AccountID && rec.Name == run.SessionName {
			rec.CurrentRun = ""
			b.saveRuntimes()
		}
	}
	b.detachTunnels(run.AccountID, run.SessionName)
	b.emitState()
	return nil
}

// Only a failure of the initial deployment can release a freshly allocated VM.
// After readiness a lost process stays offline until the next manual deployment.
func (b *RealBackend) deploymentFinished(runID string, ready bool) {
	for _, rec := range b.runtimes {
		if rec.DeployingRun != runID {
			continue
		}
		rec.DeployingRun = ""
		if ready {
			b.saveRuntimes()
		} else {
			_ = b.releaseRuntime(rec.AccountID, rec.Endpoint, "首次部署失败")
		}
		return
	}
}
