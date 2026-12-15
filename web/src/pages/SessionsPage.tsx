import { useState } from "react";
import { Radio, RotateCw } from "lucide-react";
import { api, type AppStateSnapshot } from "../api";
import { deploymentLists, type ConsoleInfo } from "../console";
import { DeploymentCard } from "./DeploymentsPage";
import { StopButton } from "./OverviewPage";

export default function SessionsPage({ state, info }: { state: AppStateSnapshot; info: ConsoleInfo }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function act(callback: () => Promise<unknown>) {
    setBusy(true);
    setError("");
    try {
      await callback();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  const { active, recent } = deploymentLists(state.runs);
  return (
    <div className="cc-stack">
      {active.map((run) => <DeploymentCard key={run.runId} {...{ run, state, info }} />)}
      <div className="cc-row">
        <h2>Colab 实例 · {state.sessions.length}</h2>
        <button className="cc-btn" disabled={busy} onClick={() => act(() => api.reattachSessions())}>
          <RotateCw />
          重新连接
        </button>
      </div>
      {error && (
        <p className="cc-error" role="alert">
          {error}
        </p>
      )}
      {state.sessions.length === 0 && !active.length && (
        <div className="cc-panel cc-empty">
          <Radio />
          <h2>当前没有运行实例</h2>
          <a className="cc-btn primary" href="#market">
            选择模型
          </a>
        </div>
      )}
      {state.sessions.map((s) => (
        <section key={s.endpoint || s.name} className="cc-panel cc-stack">
          <div className="cc-row">
            <h2>{s.name || s.endpoint}</h2>
            <span className="cc-tag">{s.gpuName || s.accelerator}</span>
          </div>
          <div className="cc-details">
            <p>
              所属账号<strong>{s.accountEmail || s.accountId}</strong>
            </p>
            <p>
              已用显存
              <strong>{s.vramTotalMib ? `${s.vramUsedMib || 0} / ${s.vramTotalMib} MiB` : "—"}</strong>
            </p>
            <p>
              估算消耗<strong>{s.spendEstimateCu?.toFixed(2) ?? "—"} CU</strong>
            </p>
            <p>
              启动时间<strong>{s.startedAt ? new Date(s.startedAt).toLocaleString() : "—"}</strong>
            </p>
          </div>
          {s.statusText && <p className="cc-muted">{s.statusText}</p>}
          <div className="cc-actions">
            <StopButton session={s} />
            {!s.isOrphan && (
              <a className="cc-btn" href="#drive">
                管理 Drive
              </a>
            )}
          </div>
        </section>
      ))}
      {recent.map((run) => (
        <DeploymentCard key={run.runId} {...{ run, state, info }} />
      ))}
      <a className="cc-link" href="#deployments">查看部署任务与日志</a>
    </div>
  );
}
