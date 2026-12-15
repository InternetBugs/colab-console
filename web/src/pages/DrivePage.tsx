import { useEffect, useRef, useState } from "react";
import {
  ArrowUpRight, Check, Download, FolderOpen, HardDrive, Pin, PinOff,
  RefreshCw, Search, Trash2, Upload,
} from "lucide-react";
import { formatBytes } from "../api.ts";
import type { AppStateSnapshot, SessionInfo } from "../types.ts";

interface DriveFile {
  id?: string;
  version?: string;
  path: string;
  size: number;
  modified: number;
  pinned: boolean;
  duplicate?: boolean;
  candidate?: boolean;
}

interface DriveState {
  mounted?: boolean;
  connected?: boolean;
  configured?: boolean;
  problem?: string;
  reconnect?: boolean;
  used?: number;
  trash?: number;
  authUrl?: string;
  total: number;
  free: number;
  files?: DriveFile[];
  saved?: string;
}

const folders = { models: "模型", workflows: "工作流", outputs: "输出" };
const button = "inline-flex min-h-9 items-center justify-center gap-1.5 rounded-lg border border-[var(--line)] px-3 text-sm hover:bg-[var(--canvas)] disabled:opacity-50";
const primary = "cc-btn primary";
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

export default function DrivePage({ state, mount }: { state: AppStateSnapshot; mount: boolean }) {
  const sessions = state.sessions.filter(s => !s.isOrphan && s.accountId === state.activeAccountId);
  const [choice, setChoice] = useState("");
  const session = mount ? sessions.find(s => s.endpoint === choice) ?? sessions[0] : undefined;
  const email = state.accounts.find(a => a.id === state.activeAccountId)?.email;
  const [result] = useState(() => new URLSearchParams(location.hash.split("?")[1]).get("result"));

  useEffect(() => {
    if (result) history.replaceState(null, "", "#drive");
  }, [result]);

  return (
    <section className="min-w-0 space-y-5 text-[var(--ink)]">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <a className={mount ? button : primary} href="#drive" aria-current={!mount ? "page" : undefined}>
            <HardDrive size={16} />服务器直连
          </a>
          <a className={mount ? primary : button} href="#drive/mount" aria-current={mount ? "page" : undefined}>实例挂载</a>
          {email && <span className={`${muted} break-all`}>{email}</span>}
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
      {result && !mount && <p role="status" className={result === "connected" ? "text-[var(--accent)]" : "text-[var(--danger)]"}>
        {result === "connected" ? "Google Drive 已连接" : result}
      </p>}
      {mount && !session ? (
        <p className="cc-panel">当前账号没有活动实例。<a href="#drive" className="cc-link">使用服务器直连管理文件</a></p>
      ) : (
        <DriveFiles key={`${state.activeAccountId}:${session?.endpoint ?? "cloud"}`} session={session} accountId={state.activeAccountId} />
      )}
    </section>
  );
}

function DriveSetup({ configured, importClient }: { configured: boolean; importClient: (file: File) => void }) {
  const callback = `${location.origin}/api/drive/cloud/callback`;
  const [copied, setCopied] = useState(false);
  const clientInput = useRef<HTMLInputElement>(null);
  return (
    <details className="text-sm" open={!configured}>
      <summary className="font-medium">{configured ? "更换 Google OAuth 客户端" : "首次连接设置"}</summary>
      <ol className="mt-3 list-decimal space-y-2 pl-5 leading-6">
        <li>在自己的 Google Cloud 项目中
          <a href="https://console.cloud.google.com/apis/library/drive.googleapis.com" target="_blank" rel="noreferrer" className="cc-link">启用 Google Drive API <ArrowUpRight /></a>。
        </li>
        <li>在 Google Auth Platform 配置同意屏幕和受众，添加 <code className="break-all">https://www.googleapis.com/auth/drive</code> 权限。使用测试模式时，把自己的 Google 邮箱加入测试用户。</li>
        <li>创建
          <a href="https://console.cloud.google.com/auth/clients/create" target="_blank" rel="noreferrer" className="cc-link">Web 应用客户端 <ArrowUpRight /></a>
          ，把下方地址填入「已获授权的重定向 URI」。</li>
      </ol>
      <div className="my-3 flex flex-wrap items-center gap-3 rounded-lg bg-[var(--canvas)] p-3">
        <code className="min-w-0 flex-1 basis-48 break-all text-xs">{callback}</code>
        <button className={button} onClick={async () => {
          try {
            await navigator.clipboard.writeText(callback);
            setCopied(true);
          } catch { setCopied(false); }
        }}>{copied ? "已复制" : "复制地址"}</button>
      </div>
      <input hidden ref={clientInput} type="file" accept=".json,application/json" onChange={e => {
        const file = e.target.files?.[0];
        if (file) importClient(file);
        e.target.value = "";
      }} />
      <button className={button} onClick={() => clientInput.current?.click()}><Upload size={15} />导入客户端 JSON</button>
      <p className={`${muted} mt-2`}>客户端密钥保存在服务器加密凭据库中，所有账号共用客户端，每个账号单独授权。</p>
    </details>
  );
}

function DriveFiles({ session, accountId }: { session?: SessionInfo; accountId: string | null }) {
  const [state, setState] = useState<DriveState>();
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [folder, setFolder] = useState("models");
  const [search, setSearch] = useState("");
  const [days, setDays] = useState(0);
  const upload = useRef<HTMLInputElement>(null);
  const { name, endpoint } = session ?? {};
  const cloud = !session;
  const ready = cloud ? state?.connected : state?.mounted;
  const initialAction = accountId ? "list" : "status";

  async function request(action: string, params: object = {}, signal?: AbortSignal) {
    const response = await fetch(`/api/drive/${cloud ? "cloud/" : ""}${action}`, {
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
      if (cloud && action === "connect" && data.authUrl) {
        window.location.assign(data.authUrl);
      } else if (action === "configure" || action === "disconnect" || data.saved) {
        if (data.saved) {
          setNotice(`已保存到 ${data.saved}`);
          setFolder("workflows");
          setSearch("");
        } else {
          setState(data);
          setNotice(action === "configure" ? "客户端已保存，请连接 Google Drive。" : "已从服务器清除该账号的 Drive 直连凭据。");
        }
        setState(await (await request(initialAction)).json());
      } else {
        setState(data);
        if (cloud && (action === "delete" || action === "expire")) {
          setNotice("已移到 Google Drive 回收站。清空回收站后才会释放容量。");
        }
      }
    } catch (e) {
      if (!signal?.aborted) {
        setError(e instanceof Error ? e.message : "Drive 操作失败，请刷新后重试");
        if (action === "continue") setState(undefined);
        if (cloud && (action === "delete" || action === "expire" || action === "pin")) {
          try {
            setState(await (await request("list")).json());
          } catch {
            setState(undefined);
          }
        }
      }
    } finally {
      if (!signal?.aborted) setBusy("");
    }
  }

  useEffect(() => {
    const controller = new AbortController();
    const timer = window.setTimeout(() => run(initialAction, {}, controller.signal), 0);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [name, endpoint, accountId]);

  async function importClient(file: File) {
    try {
      if (file.size > 32 * 1024) throw new Error("请选择 Google Cloud 下载的客户端 JSON。");
      const client = JSON.parse(await file.text());
      await run("configure", { client });
    } catch {
      setError("请选择 Google Cloud 下载的 Web 应用客户端 JSON。");
    }
  }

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

  function selected(items: DriveFile[]) {
    return cloud ? { selection: items.map(({ id, path, version }) => ({ id, path, version })) }
      : { paths: items.map(item => item.path) };
  }

  function remove(selection: DriveFile[], expiry = false) {
    const details = selection.slice(0, 5).map(f => f.path).join("\n");
    const suffix = selection.length > 5 ? `\n另有 ${selection.length - 5} 个文件` : "";
    const action = cloud ? "移到 Google Drive 回收站" : "从 Google Drive 删除";
    if (window.confirm(`将 ${selection.length} 个文件（${totalSize(selection)}）${action}？\n${details}${suffix}`)) {
      void run(expiry ? "expire" : "delete", { ...selected(selection), days });
    }
  }

  return (
    <div className="min-w-0 rounded-xl border border-[var(--line)] bg-[var(--panel)]">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-[var(--line)] px-5 py-4">
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <FolderOpen size={18} className="text-[var(--accent)]" />
          我的云端硬盘 / ColabStudio
          {ready && <span className="cc-tag">{cloud ? "已直连" : "已挂载"}</span>}
        </div>
        <div className="flex flex-wrap gap-2">
          {cloud && (ready || state?.reconnect) && <button className={button} disabled={!!busy} onClick={() => {
            if (window.confirm("清除当前账号保存在服务器的 Drive 凭据？再次直连需要重新授权。")) void run("disconnect");
          }}>断开直连</button>}
          <button className={button} disabled={!!busy} onClick={() => run(initialAction)}>
            <RefreshCw size={15} />刷新
          </button>
        </div>
      </div>
      {busy && <p className={`${muted} px-5 pt-4`} role="status">{progress}</p>}
      {error && <p className="break-words px-5 pt-4 text-sm text-red-500" role="alert">{error}</p>}
      {notice && <p className="break-words px-5 pt-4 text-sm" role="status">{notice}</p>}
      <fieldset disabled={!!busy} className="min-w-0 space-y-5 p-5">
        {state?.problem && <p className="text-[var(--danger)]" role="alert">{state.problem}</p>}
        {state && (state.total > 0 || state.used !== undefined) && <div className="space-y-2">
          <div className="flex flex-wrap justify-between gap-2 text-sm">
            {ready && <span>ColabStudio 占用 <strong>{totalSize(files)}</strong></span>}
            <span className={muted}>{state.total > 0 ? `账号可用 ${formatBytes(state.free)} / ${formatBytes(state.total)}` : `账号已用 ${formatBytes(state.used ?? 0)}`}</span>
          </div>
          {state.total > 0 && <progress aria-label="Drive 已用空间" className="block h-2 w-full accent-[var(--accent)]" value={state.total - state.free} max={state.total} />}
          {!!state.trash && <a className="cc-link" href="https://drive.google.com/drive/trash" target="_blank" rel="noreferrer">回收站占用 {formatBytes(state.trash)} <ArrowUpRight /></a>}
        </div>}
        {cloud && !ready && (state || error) ? (
          <>
            <div className="space-y-3">
              <h3 className="font-medium">在启动 GPU 之前管理文件</h3>
              <p className={muted}>为了读取 Colab 实例写入的缓存，Google 会请求整个云端硬盘的读写权限。控制台只管理「我的云端硬盘 / ColabStudio」内的模型、工作流和输出。</p>
              {!accountId ? <a href="#accounts" className={primary}>添加 Google 账号</a> :
                state?.configured && <button className={primary} onClick={() => run("connect")}>
                  {state.reconnect ? "重新连接" : "连接 Google Drive"}<ArrowUpRight size={15} />
                </button>}
            </div>
            <DriveSetup configured={!!state?.configured} importClient={importClient} />
          </>
        ) : session && state?.authUrl ? (
          <>
            <p className="text-sm">在 Google 页面选择 {session.accountEmail || "当前 Colab 账号"} 授权，完成后回到这里继续挂载。</p>
            <div className="flex flex-wrap gap-2">
              <a className={button} href={state.authUrl} target="_blank" rel="noopener noreferrer">打开 Google 授权页<ArrowUpRight size={15} /></a>
              <button className={primary} onClick={() => run("continue")}><Check size={16} />已授权，继续</button>
              <button className={button} onClick={() => run("cancel")}>取消授权</button>
            </div>
          </>
        ) : session && state && !state.mounted ? (
          <div className="flex flex-wrap items-center justify-between gap-4">
            <p className={muted}>挂载后，当前会话可读取模型、工作流和输出文件。</p>
            <button className={primary} onClick={() => run("mount")}>挂载 Google Drive</button>
          </div>
        ) : ready ? (
          <>
            <div className="flex flex-wrap items-center gap-2">
              <span className={`${muted} mr-auto`}>已识别 {duplicates} 个重复文件</span>
              {!cloud && <button className={button} disabled={!files.some(f => f.candidate)} onClick={() => run("verify")}>核对同大小文件</button>}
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
                    <button className={button} aria-pressed={file.pinned} onClick={() => run("pin", { ...selected([file]), pinned: !file.pinned })}>
                      {file.pinned ? <><PinOff size={14} />取消固定</> : <><Pin size={14} />固定</>}
                    </button>
                    {cloud && file.id ? (
                      <a className={button} href={`https://drive.google.com/file/d/${encodeURIComponent(file.id)}/view`} target="_blank" rel="noopener noreferrer">在 Drive 打开<ArrowUpRight size={14} /></a>
                    ) : file.size <= 128 * 1024 * 1024 ? (
                      <button className={button} onClick={() => run("download", { paths: [file.path] })}><Download size={14} />下载</button>
                    ) : (
                      <a className={button} href={`https://drive.google.com/drive/search?q=${encodeURIComponent(file.path.split("/").pop()!)}`} target="_blank" rel="noopener noreferrer">在 Drive 查找<ArrowUpRight size={14} /></a>
                    )}
                    <button className={button} disabled={file.pinned} onClick={() => remove([file])}><Trash2 size={14} />{cloud ? "移到回收站" : "删除"}</button>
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
