import { useEffect, useRef, useState } from "react";
import {
  ArrowUpRight, Check, Download, FolderOpen, HardDrive, Pin, PinOff,
  RefreshCw, Search, Trash2, Upload,
} from "lucide-react";
import { formatBytes } from "../api.ts";
import type { AppStateSnapshot, SessionInfo } from "../types.ts";

interface DriveFile {
  path: string;
  size: number;
  modified: number;
  pinned: boolean;
  duplicate?: boolean;
  candidate?: boolean;
}

interface DriveState {
  mounted: boolean;
  authUrl?: string;
  total: number;
  free: number;
  files?: DriveFile[];
  saved?: string;
}

const folders = { models: "模型", workflows: "工作流", outputs: "输出" };
const button = "inline-flex min-h-9 items-center justify-center gap-1.5 rounded-lg border border-[var(--line)] px-3 text-sm hover:bg-[var(--canvas)] disabled:opacity-50";
const primary = "inline-flex min-h-9 items-center justify-center gap-1.5 rounded-lg bg-[var(--accent)] px-4 text-sm font-medium text-white disabled:opacity-50";
const muted = "text-sm text-[var(--muted)]";

function saveBlob(data: Blob, filename: string) {
  const link = document.createElement("a");
  link.href = URL.createObjectURL(data);
  link.download = filename;
  link.click();
  window.setTimeout(() => URL.revokeObjectURL(link.href), 1000);
}

function totalSize(items: DriveFile[]) {
  return formatBytes(items.reduce((sum, file) => sum + file.size, 0));
}

export default function DrivePage({ state }: { state: AppStateSnapshot }) {
  const sessions = state.sessions.filter(s => !s.isOrphan && s.accountId === state.activeAccountId);
  const [choice, setChoice] = useState("");
  const session = sessions.find(s => s.endpoint === choice) ?? sessions[0];
  const email = state.accounts.find(a => a.id === state.activeAccountId)?.email;

  return (
    <section className="min-w-0 space-y-5 text-[var(--ink)]">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="flex items-center gap-2 text-xl font-semibold"><HardDrive size={22} />Drive 缓存</h2>
          <p className={`${muted} mt-1 break-all`}>{email ?? "请先在账号管理中登录 Google 账号"}</p>
        </div>
        {session && (
          <label className={`${muted} flex items-center gap-2`}>
            活动会话
            <select className={`${button} max-w-56 bg-[var(--panel)] text-[var(--ink)]`}
              value={session.endpoint} onChange={e => setChoice(e.target.value)}>
              {sessions.map(s => <option key={s.endpoint} value={s.endpoint}>{s.name}</option>)}
            </select>
          </label>
        )}
      </div>
      {session ? (
        <DriveFiles key={`${session.accountId}:${session.endpoint}`} session={session} />
      ) : email ? (
        <p className={`${muted} border-t border-[var(--line)] py-6`}>请先在实例页创建会话，或切换到已有活动会话的账号。</p>
      ) : null}
    </section>
  );
}

function DriveFiles({ session }: { session: SessionInfo }) {
  const [state, setState] = useState<DriveState>();
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [folder, setFolder] = useState("models");
  const [search, setSearch] = useState("");
  const [days, setDays] = useState(0);
  const upload = useRef<HTMLInputElement>(null);
  const { name, endpoint, accountId } = session;

  async function request(action: string, params: object = {}, signal?: AbortSignal) {
    const response = await fetch(`/api/drive/${action}`, {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ session: name, accountId, endpoint, ...params }), signal,
    });
    if (!response.ok) {
      const data = await response.json().catch(() => ({}));
      throw new Error(data.error || `Drive 请求失败（HTTP ${response.status}）`);
    }
    return response;
  }

  async function run(action: string, params: object = {}, signal?: AbortSignal) {
    setBusy(action);
    setError("");
    setNotice("");
    try {
      const response = await request(action, params, signal);
      if (action === "download") {
        const file = (params as { paths: string[] }).paths[0];
        saveBlob(await response.blob(), file.split("/").pop()!);
        return;
      }
      const data: DriveState = await response.json();
      if (data.saved) {
        setNotice(`已保存到 ${data.saved}`);
        setFolder("workflows");
        setSearch("");
        setState(await (await request("list")).json());
      } else {
        setState(data);
      }
    } catch (e) {
      if (!signal?.aborted) {
        setError(e instanceof Error ? e.message : "Drive 操作失败，请刷新后重试");
        if (action === "continue") setState(undefined);
      }
    } finally {
      if (!signal?.aborted) setBusy("");
    }
  }

  useEffect(() => {
    const controller = new AbortController();
    const timer = window.setTimeout(() => run("list", {}, controller.signal), 0);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [name, endpoint, accountId]);

  async function importWorkflow(file: File) {
    try {
      if (file.size > 2 * 1024 * 1024) throw new Error("请选择 2 MiB 以内的工作流文件");
      const workflow: unknown = JSON.parse(await file.text());
      await run("workflow", { name: file.name, workflow });
    } catch (e) {
      setError(e instanceof SyntaxError ? "请选择有效的工作流 JSON 文件" : String(e));
    }
  }

  const files = state?.files ?? [];
  const items = files.filter(file => file.path.startsWith(`${folder}/`));
  const matched = items.filter(file => file.path.toLowerCase().includes(search.trim().toLowerCase()));
  const expired = days ? items.filter(file => !file.pinned && file.modified < Date.now() / 1000 - days * 86400) : [];
  const duplicates = files.filter(file => file.duplicate).length;
  const progress = busy === "verify" ? "正在核对同大小文件的内容…" : busy === "mount" || busy === "continue" ? "正在挂载 Drive…" : "正在处理…";

  function remove(selection: DriveFile[], expiry = false) {
    const details = selection.slice(0, 5).map(f => f.path).join("\n");
    const suffix = selection.length > 5 ? `\n另有 ${selection.length - 5} 个文件` : "";
    if (window.confirm(`从 Google Drive 删除 ${selection.length} 个文件（${totalSize(selection)}）？\n${details}${suffix}`)) {
      void run(expiry ? "expire" : "delete", { paths: selection.map(f => f.path), days });
    }
  }

  return (
    <div className="min-w-0 rounded-xl border border-[var(--line)] bg-[var(--panel)]">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-[var(--line)] px-5 py-4">
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <FolderOpen size={18} className="text-[var(--accent)]" />
          我的云端硬盘 / ColabStudio
          {state?.mounted && <span className={muted}>已挂载</span>}
        </div>
        <button className={button} disabled={!!busy} onClick={() => run("list")}>
          <RefreshCw size={15} />刷新
        </button>
      </div>
      {busy && <p className={`${muted} px-5 pt-4`} role="status">{progress}</p>}
      {error && <p className="break-words px-5 pt-4 text-sm text-red-500" role="alert">{error}</p>}
      {notice && <p className="break-words px-5 pt-4 text-sm" role="status">{notice}</p>}
      <fieldset disabled={!!busy} className="min-w-0 space-y-5 p-5">
        {state?.authUrl ? (
          <>
            <p className="text-sm">在 Google 页面选择 {session.accountEmail || "当前 Colab 账号"} 授权，完成后回到这里继续挂载。</p>
            <div className="flex flex-wrap gap-2">
              <a className={button} href={state.authUrl} target="_blank" rel="noopener noreferrer">打开 Google 授权页<ArrowUpRight size={15} /></a>
              <button className={primary} onClick={() => run("continue")}><Check size={16} />已授权，继续</button>
              <button className={button} onClick={() => run("cancel")}>取消授权</button>
            </div>
          </>
        ) : state && !state.mounted ? (
          <div className="flex flex-wrap items-center justify-between gap-4">
            <p className={muted}>挂载后，当前会话可读取模型、工作流和输出文件。</p>
            <button className={primary} onClick={() => run("mount")}>挂载 Google Drive</button>
          </div>
        ) : state?.mounted ? (
          <>
            <div className="space-y-2">
              <div className="flex flex-wrap justify-between gap-2 text-sm">
                <span>ColabStudio 占用 <strong>{totalSize(files)}</strong></span>
                <span className={muted}>Drive 可用 {formatBytes(state.free)} / {formatBytes(state.total)}</span>
              </div>
              {state.total > 0 && <progress aria-label="Drive 已用空间" className="block h-2 w-full accent-[var(--accent)]" value={state.total - state.free} max={state.total} />}
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <span className={`${muted} mr-auto`}>已识别 {duplicates} 个重复文件</span>
              <button className={button} disabled={!files.some(f => f.candidate)} onClick={() => run("verify")}>核对同大小文件</button>
              <button className={button} onClick={() => saveBlob(new Blob([JSON.stringify(files, null, 2)], {type: "application/json"}), "ColabStudio.json")}>
                <Download size={15} />导出清单
              </button>
            </div>
            <div className="flex flex-wrap items-center justify-between gap-3 border-b border-[var(--line)]">
              <div className="flex gap-5">
                {Object.entries(folders).map(([id, label]) => (
                  <button key={id} onClick={() => { setFolder(id); setSearch(""); }}
                    aria-pressed={folder === id}
                    className={`border-b-2 py-3 text-sm ${folder === id ? "border-[var(--accent)] font-semibold text-[var(--accent)]" : "border-transparent text-[var(--muted)]"}`}>
                    {label}
                  </button>
                ))}
              </div>
              <label className={`${muted} mb-2 flex items-center gap-2`}>
                <Search size={15} />
                <input className="w-40 bg-transparent" type="search" placeholder="搜索文件名或路径" value={search} onChange={e => setSearch(e.target.value)} />
              </label>
            </div>
            <div className="flex flex-wrap items-center gap-3">
              <span className={`${muted} mr-auto`}>{matched.length} 个文件，共 {totalSize(matched)}</span>
              {folder === "models" && (
                <>
                  <select className={`${button} bg-[var(--panel)]`} aria-label="模型过期时间" value={days} onChange={e => setDays(Number(e.target.value))}>
                    <option value={0}>选择过期时间</option>
                    {[7, 30, 60, 90, 180].map(n => <option key={n} value={n}>{n} 天前修改且未固定</option>)}
                  </select>
                  {days > 0 && <button className={button} disabled={!expired.length} onClick={() => remove(expired, true)}>清理全部过期模型（{expired.length}）</button>}
                </>
              )}
              {folder === "workflows" && (
                <>
                  <input ref={upload} hidden type="file" accept=".json,application/json" onChange={e => {
                    const file = e.target.files?.[0];
                    if (file) void importWorkflow(file);
                    e.target.value = "";
                  }} />
                  <button className={button} onClick={() => upload.current?.click()}><Upload size={15} />上传工作流</button>
                </>
              )}
            </div>
            <ul className="divide-y divide-[var(--line)]">
              {matched.map(file => (
                <li key={file.path} className="flex flex-wrap items-center gap-3 py-3">
                  <div className="min-w-0 flex-1 basis-56">
                    <p className="break-all text-sm font-medium">{file.path.slice(folder.length + 1)}</p>
                    <div className={`${muted} mt-1 flex flex-wrap gap-3`}>
                      <span>{formatBytes(file.size)}</span>
                      <time>{new Date(file.modified * 1000).toLocaleDateString("zh-CN")}</time>
                      {file.duplicate && <strong className="text-[var(--accent)]">重复</strong>}
                      {file.candidate && <span>大小相同，待核对</span>}
                    </div>
                  </div>
                  <div className="flex flex-wrap gap-2">
                    <button className={button} aria-pressed={file.pinned} onClick={() => run("pin", { paths: [file.path], pinned: !file.pinned })}>
                      {file.pinned ? <><PinOff size={14} />取消固定</> : <><Pin size={14} />固定</>}
                    </button>
                    {file.size <= 128 * 1024 * 1024 ? (
                      <button className={button} onClick={() => run("download", { paths: [file.path] })}><Download size={14} />下载</button>
                    ) : (
                      <a className={button} href={`https://drive.google.com/drive/search?q=${encodeURIComponent(file.path.split("/").pop()!)}`} target="_blank" rel="noopener noreferrer">在 Drive 查找<ArrowUpRight size={14} /></a>
                    )}
                    <button className={button} disabled={file.pinned} onClick={() => remove([file])}><Trash2 size={14} />删除</button>
                  </div>
                </li>
              ))}
            </ul>
            {!matched.length && <p className={`${muted} py-4 text-center`}>{search ? "没有匹配的文件" : `ColabStudio/${folder} 中暂无文件`}</p>}
          </>
        ) : null}
      </fieldset>
    </div>
  );
}
