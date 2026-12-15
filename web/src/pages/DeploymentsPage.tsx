import { useState } from "react";
import { ArrowUpRight, ExternalLink, ListChecks, Square } from "lucide-react";
import { api, pickText, type AppStateSnapshot, type PluginRun } from "../api";
import { deploymentLists, deploymentName, isDeploying, runLabel, type ConsoleInfo } from "../console";

interface Props {
  state: AppStateSnapshot;
  info: ConsoleInfo;
}

export function CancelRunButton({ run }: { run: PluginRun }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const ready = run.state === "ready";
  const pending = busy || run.state === "cancelling";

  async function cancel() {
    const name = deploymentName(run);
    const prompt = ready
      ? `停止模型「${name}」？实例会继续计费，直到释放。`
      : `取消部署「${name}」？本次新申请的实例会被释放，复用的实例会保留。`;
    if (!window.confirm(prompt)) return;
    setBusy(true);
    setError("");
    try {
      await api.cancelRun(run.runId, !ready);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <button type="button" className="cc-btn danger" disabled={pending} onClick={cancel}>
        <Square />
        {ready ? (pending ? "正在停止" : "停止模型") : (pending ? "正在取消" : "取消部署")}
      </button>
      {error && <p className="cc-error" role="alert">{error}</p>}
    </>
  );
}

export function DeploymentCard({ run, state, info }: Props & { run: PluginRun }) {
  const active = isDeploying(run);
  const image = run.pluginId === "comfyui";
  const account = state.accounts.find((a) => a.id === run.accountId);
  const stage = state.plugins.find((p) => p.id === run.pluginId)?.stages?.find((s) => s.id === run.stage);
  const phase = pickText(stage?.label, "zh-CN") || run.stage;
  const progress = run.progress == null ? null : Math.round(run.progress * (run.progress > 1 ? 1 : 100));
  const owner = account?.label || account?.email || run.accountId;
  return (
    <section className="cc-panel cc-stack cc-deployment" data-state={run.state}>
      <div className="cc-row">
        <div className="cc-grow">
          <div className="cc-actions">
            <h2>{deploymentName(run)}</h2>
            <span className={`cc-tag${active ? " active" : ""}`}>{runLabel[run.state] || run.state}</span>
          </div>
          <p className="cc-muted cc-deployment-meta">
            {owner && <span>{owner}</span>}
            {run.sessionName && <span>{run.sessionName}</span>}
            <time dateTime={run.startedAt}>{new Date(run.startedAt).toLocaleString()}</time>
          </p>
        </div>
        {active && <CancelRunButton run={run} />}
      </div>
      {(phase || run.message || active) && (
        <div>
          <div className="cc-row" role="status">
            <p className="cc-grow">
              {phase && run.state !== "cancelled" && <strong>{phase}　</strong>}
              {run.message}
            </p>
            {active && progress != null && <span>{progress}%</span>}
          </div>
          {active && (
            <progress className="cc-progress" aria-label="部署进度" value={progress ?? undefined} max={100} />
          )}
        </div>
      )}
      {run.state === "ready" && (
        <div className="cc-actions">
          <a href={image ? "#images" : "#chat"} className="cc-btn primary">
            {image ? "图片工作台" : "开始对话"}
          </a>
          {image && (
            <a href={info.comfyUrl} target="_blank" rel="noreferrer" className="cc-btn">
              ComfyUI <ExternalLink />
            </a>
          )}
          <CancelRunButton run={run} />
        </div>
      )}
      {run.logs.length > 0 && (
        <details open={active || run.state === "failed"}>
          <summary>部署日志</summary>
          <pre className="cc-log">{run.logs.join("\n")}</pre>
        </details>
      )}
    </section>
  );
}

export default function DeploymentsPage({ state, info }: Props) {
  const { active, recent } = deploymentLists(state.runs);
  return (
    <div className="cc-stack">
      {active.map((run) => <DeploymentCard key={run.runId} {...{ run, state, info }} />)}
      <div className={recent.length ? "cc-row" : "cc-toolbar"}>
        {recent.length > 0 && <h2>最近任务</h2>}
        <a className="cc-link" href="#history">全部部署记录 <ArrowUpRight /></a>
      </div>
      {recent.map((run) => <DeploymentCard key={run.runId} {...{ run, state, info }} />)}
      {!state.runs.length && (
        <div className="cc-panel cc-empty">
          <ListChecks />
          <h2>暂无部署任务</h2>
          <a className="cc-btn primary" href="#market">选择模型</a>
        </div>
      )}
    </div>
  );
}
