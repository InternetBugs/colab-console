import { useState } from "react";
import { ExternalLink, Radio, RotateCw, Square } from "lucide-react";
import { api, pickText, type AppStateSnapshot } from "../api";
import { modelName, runLabel, type ConsoleInfo } from "../console";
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
  const runs = [...state.runs].sort((a, b) => b.startedAt.localeCompare(a.startedAt));
  return (
    <div className="cc-stack">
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
      {state.sessions.length === 0 && (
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
              <a className="cc-btn" href="#drive/mount">
                管理 Drive
              </a>
            )}
          </div>
        </section>
      ))}
      {runs.slice(0, 10).map((run) => {
        const image = run.pluginId === "comfyui";
        const stage = state.plugins
          .find((p) => p.id === run.pluginId)
          ?.stages?.find((s) => s.id === run.stage);
        return (
          <section className="cc-panel cc-stack" key={run.runId}>
            <div className="cc-row">
              <h2>{modelName(run)}</h2>
              <span className="cc-tag">{runLabel[run.state] || run.state}</span>
            </div>
            <p className="cc-muted">
              {run.sessionName} · {pickText(stage?.label, "zh-CN") || run.stage}　{run.message}
            </p>
            {run.progress != null && (
              <progress className="cc-progress" value={run.progress} max={run.progress > 1 ? 100 : 1} />
            )}
            <div className="cc-actions">
              {run.state === "ready" && (
                <>
                  <a href={image ? "#images" : "#chat"} className="cc-btn primary">
                    {image ? "图片工作台" : "开始对话"}
                  </a>
                  {image && (
                    <a href={info.comfyUrl} target="_blank" rel="noreferrer" className="cc-btn">
                      ComfyUI <ExternalLink />
                    </a>
                  )}
                </>
              )}
              {["running", "ready", "starting"].includes(run.state) && (
                <button
                  className="cc-btn"
                  disabled={busy}
                  onClick={() => {
                    if (
                      confirm(
                        run.state === "ready"
                          ? "停止模型进程？需要结束计费时，请选择释放实例。"
                          : "取消本次部署？新申请的实例会被释放。",
                      )
                    )
                      void act(() => api.cancelRun(run.runId));
                  }}
                >
                  <Square />
                  {run.state === "ready" ? "停止模型" : "取消部署"}
                </button>
              )}
            </div>
            <details open={run.state === "running" || run.state === "failed"}>
              <summary>部署日志</summary>
              <pre className="cc-log">{run.logs.join("\n") || "暂无日志"}</pre>
            </details>
          </section>
        );
      })}
    </div>
  );
}
