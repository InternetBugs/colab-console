import { useState } from "react";
import { ArrowRight, ArrowUpRight, Box, Cpu, Image, Plus, Power, Sparkles } from "lucide-react";
import { api, type AppStateSnapshot, type SessionInfo } from "../api";
import { DeploymentProgress } from "../components/DeploymentProgress";
import { deploymentName, isDeploying, localDate, runLabel, type ConsoleInfo, type Stats, type Template } from "../console";
import { CancelRunButton } from "./DeploymentsPage";

export function StopButton({ session }: { session: SessionInfo }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function stop() {
    if (!confirm(`释放 ${session.name || session.endpoint}？实例上的临时文件、模型和运行中的任务将被清除。`))
      return;
    setBusy(true);
    try {
      await api.stopSession({
        sessionName: session.name,
        endpoint: session.endpoint,
        accountId: session.accountId,
      });
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <>
      <button className="cc-btn danger" onClick={stop} disabled={busy}>
        <Power />
        {busy ? "正在释放" : "释放实例"}
      </button>
      {error && <p role="alert">{error}</p>}
    </>
  );
}

export default function OverviewPage({
  state,
  stats,
  templates,
  info,
}: {
  state: AppStateSnapshot;
  stats: Stats;
  templates: Template[];
  info: ConsoleInfo;
}) {
  const account = state.accounts.find((a) => a.id === state.activeAccountId || a.isActive);
  const usage = account?.usage;
  const today = stats.daily.find((d) => d.day === localDate());
  const deploying = state.runs.find(isDeploying);
  const run = deploying ?? state.runs.find((r) => r.state === "ready");
  const session = run
    ? state.sessions.find((s) => s.accountId === run.accountId && s.name === run.sessionName)
    : state.sessions.find((s) => s.managedByApp);
  const image = run?.pluginId === "comfyui";
  const pinned = templates.filter((t) => t.favorite);
  const recommended = [...templates].sort((a, b) => rank(a) - rank(b));
  function rank(t: Template) {
    if (/qwen4/i.test(t.name) && t.gpu === "L4") return 0;
    if (/flux/i.test(t.name)) return 1;
    if (/gemma/i.test(t.name)) return 2;
    if (/qwen.image/i.test(t.name)) return 3;
    return 4;
  }
  const days = Array.from({ length: 7 }, (_, i) => {
    const d = new Date();
    d.setDate(d.getDate() - 6 + i);
    return { day: localDate(d), amount: stats.daily.find((item) => item.day === localDate(d))?.cu ?? 0 };
  });
  const peak = Math.max(1, ...days.map((d) => d.amount));
  return (
    <div className="cc-stack">
      <section className="cc-panel cc-metrics">
        <div>
          <span>可用算力</span>
          <strong>
            {usage?.balance.toFixed(1) ?? "—"} <small>CU</small>
          </strong>
        </div>
        <div>
          <span>消耗速率</span>
          <strong>
            {usage?.rate.toFixed(2) ?? "—"} <small>CU/h</small>
          </strong>
        </div>
        <div>
          <span>今日消耗</span>
          <strong>
            {(today?.cu ?? 0).toFixed(2)} <small>CU</small>
          </strong>
        </div>
        <div>
          <span>今日请求</span>
          <strong>
            {today?.requests ?? 0} <small>次</small>
          </strong>
        </div>
      </section>
      <div className="cc-grid">
        <section className="cc-panel cc-runtime">
          <div className="cc-row">
            <h2>当前运行环境</h2>
            <span className="cc-tag">
              <i className={`cc-dot ${session ? "on" : ""}`} />
              {run ? runLabel[run.state] : session ? "空闲" : "未启动"}
            </span>
          </div>
          <div className="cc-runtime-body">
            <div className="cc-chip">
              <Cpu strokeWidth={1.3} />
            </div>
            <div>
              <h3>
                {run
                  ? deploymentName(run)
                  : session
                    ? session.name
                    : account
                      ? "选择模型开始部署"
                      : "连接你的 Google 账号"}
              </h3>
              {(session || !deploying) && (
                <p className="cc-muted">
                  {session
                    ? `${session.gpuName || session.accelerator} · ${session.name}`
                    : account
                      ? "部署时申请 GPU，闲置后自动释放。"
                      : "授权后可查看 Colab 余额并申请 GPU。"}
                </p>
              )}
            </div>
          </div>
          {deploying && <DeploymentProgress run={deploying} />}
          {session?.vramTotalMib ? (
            <div>
              <div className="cc-row cc-muted">
                <span>显存</span>
                <span>
                  {((session.vramUsedMib || 0) / 1024).toFixed(1)} /{" "}
                  {(session.vramTotalMib / 1024).toFixed(1)} GiB
                </span>
              </div>
              <progress className="cc-progress" aria-label="显存" max={session.vramTotalMib} value={session.vramUsedMib || 0} />
            </div>
          ) : null}
          <div className="cc-actions">
            {run?.state === "ready" ? (
              <a className="cc-btn primary" href={image ? "#images" : "#chat"}>
                {image ? "生成图片" : "开始对话"}
                <ArrowRight />
              </a>
            ) : run ? (
              <a className="cc-btn primary" href="#deployments">
                部署进度 <ArrowRight />
              </a>
            ) : account ? (
              <a className="cc-btn primary" href="#market">
                <Plus />
                部署模型
              </a>
            ) : (
              <a className="cc-btn primary" href="#accounts">
                连接账号 <ArrowRight />
              </a>
            )}
            {deploying ? (
              <CancelRunButton key={deploying.runId} run={deploying} />
            ) : session ? (
              <StopButton session={session} />
            ) : (
              <a className="cc-btn" href={account ? "#templates" : "#market"}>
                {account ? "我的模板" : "浏览模型"}
              </a>
            )}
            {image && run?.state === "ready" && (
              <a href={info.comfyUrl} className="cc-btn" target="_blank" rel="noreferrer">
                ComfyUI <ArrowUpRight />
              </a>
            )}
          </div>
        </section>
        <section className="cc-panel cc-usage">
          <div className="cc-row">
            <h2>近 7 天消耗</h2>
            <a href="#history" className="cc-link">
              详情 <ArrowUpRight />
            </a>
          </div>
          <strong>
            {days.reduce((total, d) => total + d.amount, 0).toFixed(2)} <small>CU</small>
          </strong>
          <div className="cc-bars">
            {days.map(({ day, amount }) => (
              <div key={day} title={`${day} · ${amount.toFixed(2)} CU`}>
                <div>
                  <i style={{ height: `${(amount / peak) * 100}%` }} />
                </div>
                <span>{day.slice(5).replace("-", "/")}</span>
              </div>
            ))}
          </div>
        </section>
      </div>
      <section className="cc-panel cc-shortcuts">
        <div className="cc-row">
          <h2>{pinned.length ? "我的收藏" : "快速部署"}</h2>
          <a className="cc-link" href="#market">
            模型市场 <ArrowUpRight />
          </a>
        </div>
        {(pinned.length ? pinned : recommended).slice(0, 4).map((t) => (
          <a className="cc-template" key={t.id} href={`#${t.builtin ? "market" : "templates"}/${t.id}`}>
            <span
              className={`cc-symbol ${t.pluginId === "comfyui" ? "violet" : t.gpu === "T4" ? "blue" : ""}`}
            >
              {t.pluginId === "comfyui" ? <Image /> : t.gpu === "T4" ? <Box /> : <Sparkles />}
            </span>
            <div>
              <strong>{t.name}</strong>
              <small>
                {t.pluginId === "comfyui" ? "图片生成" : "大语言模型"} ·{" "}
                {t.sizeGB ? `${t.sizeGB.toFixed(1)} GB` : t.alias}
              </small>
            </div>
            <span className="cc-tag">{t.gpu}</span>
            <ArrowRight size={17} />
          </a>
        ))}
      </section>
    </div>
  );
}
