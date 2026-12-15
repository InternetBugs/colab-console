import { useEffect, useState } from "react";
import { ArrowUpCircle, ExternalLink, RefreshCw, RotateCcw } from "lucide-react";

type UpdateStatus = {
  current: string;
  latest: string;
  available: boolean;
  checkedAt: string;
  checking: boolean;
  checkError: string;
  mode: string;
  previous: string;
  phase: string;
};

type Change = { action: "upgrade" | "rollback"; version: string };

const phases: Record<string, string> = {
  queued: "已提交请求，等待宿主机处理。",
  upgrading: "正在校验版本、备份并升级。服务重启后将自动重连。",
  rolling_back: "正在保存当前数据并恢复旧版本。服务重启后将自动重连。",
  succeeded: "版本切换已完成。刷新页面即可载入对应版本的界面。",
  recovered: "版本切换中断，已恢复原版本和数据。请查看宿主机更新日志。",
  failed: "宿主机拒绝了请求或校验失败，请检查更新日志。",
};

async function request(action = "", change?: Change, signal?: AbortSignal): Promise<UpdateStatus> {
  const response = await fetch(`/api/updates${action ? `/${action}` : ""}`, {
    method: action ? "POST" : "GET",
    headers: { "Content-Type": "application/json" },
    body: action ? JSON.stringify(change ? { version: change.version, confirm: true } : {}) : undefined,
    cache: "no-store",
    signal,
  });
  const data = await response.json().catch(() => null);
  if (!response.ok || !data?.current) {
    throw new Error(data?.error || "无法读取更新状态，请稍后重试。");
  }
  return data;
}

const button = "inline-flex min-h-10 items-center justify-center gap-2 rounded-lg border border-[var(--line)] bg-[var(--panel)] px-3 text-sm font-medium hover:bg-[var(--canvas)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent)] disabled:cursor-wait disabled:opacity-60";

export default function Updates() {
  const [status, setStatus] = useState<UpdateStatus>();
  const [pending, setPending] = useState<Change>();
  const [sending, setSending] = useState(false);
  const [error, setError] = useState("");
  const active = !!status && ["queued", "upgrading", "rolling_back"].includes(status.phase);
  const polling = active || status?.checking;
  const busy = sending || polling;

  useEffect(() => {
    if (sending || (status && !polling)) return;
    const controller = new AbortController();
    let timer: number;
    async function read() {
      try {
        const next = await request("", undefined, controller.signal);
        if (!controller.signal.aborted) {
          setStatus(next);
          setError("");
        }
      } catch {
        if (controller.signal.aborted) return;
        setError(active ? "等待服务重启，正在重新连接…" : "暂时无法读取更新状态，请重试。");
        if (polling) timer = window.setTimeout(read, 3000);
      }
    }
    timer = window.setTimeout(read, polling ? 2000 : 0);
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [status, polling, active, sending]);

  async function submit(change?: Change) {
    setSending(true);
    setError("");
    setPending(undefined);
    try {
      setStatus(await request(change?.action ?? "check", change));
    } catch (err) {
      if (change && err instanceof TypeError) {
        // The worker may have stopped the process before the 202 reached us.
        setStatus((old) => old && { ...old, phase: "queued" });
      } else {
        setError(err instanceof Error ? err.message : "操作失败，请重试。");
      }
    } finally {
      setSending(false);
    }
  }

  return (
    <section aria-label="版本更新" className="min-w-0 space-y-4 rounded-xl border border-[var(--line)] bg-[var(--panel)] p-4 text-[color:var(--ink)] sm:p-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h3 className="text-base font-semibold">版本更新</h3>
        <button type="button" className={button} disabled={busy || !!pending} onClick={() => void submit()}>
          <RefreshCw size={16} aria-hidden className={busy ? "motion-safe:animate-spin" : ""} />
          {status?.checking || (sending && !active) ? "正在处理…" : "检查更新"}
        </button>
      </div>
      {status && (
        <>
          <div className="flex flex-wrap items-baseline gap-x-5 gap-y-2 text-sm">
            <span>当前版本 <strong className="break-all font-semibold tabular-nums">{status.current}</strong></span>
            {status.latest && (
              <a className="inline-flex items-center gap-1 text-[color:var(--accent)] underline-offset-4 hover:underline"
                 href={`https://github.com/InternetBugs/colab-console/releases/tag/${encodeURIComponent(status.latest)}`}
                 target="_blank" rel="noreferrer">
                {status.available ? "新版本" : "最新正式版"} {status.latest} <ExternalLink size={14} aria-hidden />
              </a>
            )}
          </div>
          <div className="space-y-1 text-sm leading-relaxed text-[color:var(--muted)]" aria-live="polite">
            {status.checkedAt && <p>上次检查 {new Date(status.checkedAt).toLocaleString("zh-CN")}</p>}
            {status.checkError && <p>{status.checkError}</p>}
            {phases[status.phase] && <p>{phases[status.phase]}</p>}
            {!status.mode && !active && <p>网页升级需要宿主机更新服务，请使用一键安装脚本配置。</p>}
          </div>
          {!!status.mode && !active && !pending && (status.available || status.previous) && (
            <div className="flex flex-wrap gap-2">
              {status.available && (
                <button type="button" className={`${button} text-[color:var(--accent)]`} disabled={busy}
                        onClick={() => setPending({ action: "upgrade", version: status.latest })}>
                  <ArrowUpCircle size={16} aria-hidden />升级到 {status.latest}
                </button>
              )}
              {status.previous && (
                <button type="button" className={button} disabled={busy}
                        onClick={() => setPending({ action: "rollback", version: status.previous })}>
                  <RotateCcw size={16} aria-hidden />回滚到 {status.previous}
                </button>
              )}
            </div>
          )}
          {pending && (
            <div role="group" aria-label="确认版本切换" className="space-y-3 rounded-lg bg-[var(--canvas)] p-4 text-sm">
              <p className="font-semibold">{pending.action === "upgrade" ? "升级" : "回滚"}到 {pending.version}？</p>
              <p className="leading-relaxed">
                控制台将短暂停机，先备份数据库、密钥和配置。
                {pending.action === "rollback" && "回滚会用上次升级前的备份替换当前数据，之后的更改只保留在宿主机备份中。"}
              </p>
              <div className="flex flex-wrap gap-2">
                <button type="button" className={button} onClick={() => setPending(undefined)}>取消</button>
                <button type="button" className={`${button} text-[color:var(--accent)]`} onClick={() => void submit(pending)}>
                  {pending.action === "upgrade" ? "确认升级" : "确认回滚"}
                </button>
              </div>
            </div>
          )}
        </>
      )}
      {error && <p role="alert" className="text-sm">{error}</p>}
    </section>
  );
}
