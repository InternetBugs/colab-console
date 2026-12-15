import { useEffect, useState } from "react";
import type { PluginRun } from "../api";

function ElapsedTime({ startedAt }: { startedAt: string }) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  const start = Date.parse(startedAt);
  if (!Number.isFinite(start)) return null;
  const seconds = Math.max(0, Math.floor((now - start) / 1000));
  const minutes = Math.floor(seconds / 60);
  return (
    <span className="cc-muted">
      已用时 {minutes > 0 && `${minutes} 分 `}{seconds % 60} 秒
    </span>
  );
}

export function DeploymentProgress({ run, title }: { run: PluginRun; title?: string }) {
  const value = run.state === "running" ? run.progress : null;
  const percent = value == null ? undefined : Math.max(0, Math.min(100, value > 1 ? value : value * 100));
  const file = run.state === "running" && (run.stage === "download" || run.stage === "models");
  const label = file ? "当前文件进度" : "部署进度";
  return (
    <div className="cc-deployment-progress">
      <div className="cc-row">
        <strong className="cc-grow" role="status">{title || run.message}</strong>
        <ElapsedTime startedAt={run.startedAt} />
        {percent != null && (
          <strong className="cc-percent">
            {file && "当前文件 "}{percent > 0 && percent < 1 ? "<1" : Math.floor(percent)}%
          </strong>
        )}
      </div>
      <progress className="cc-progress" aria-label={label} value={percent} max={100} />
      {title && run.message && <p className="cc-muted" role="status">{run.message}</p>}
    </div>
  );
}
