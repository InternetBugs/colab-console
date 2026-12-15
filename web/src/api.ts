import type {
  Accelerator,
  AppSettings,
  AppStateSnapshot,
  BackendMode,
  EnvironmentReport,
  HfRepoInspection,
  LocalTunnel,
  LocalizedText,
  PluginManifest,
  PluginRun,
  ProvisionSpec,
  PublicTunnel,
  RunStartRequest,
  SessionInfo,
} from "./types.ts";

export type {
  Accelerator,
  AppSettings,
  AppStateSnapshot,
  BackendMode,
  EnvironmentReport,
  HfRepoInspection,
  LocalTunnel,
  LocalizedText,
  PluginManifest,
  PluginRun,
  ProvisionSpec,
  PublicTunnel,
  RunStartRequest,
  SessionInfo,
};

export async function requestJson<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, {
    ...init,
    headers: {
      "Content-Type": "application/json",
      ...(init?.headers || {}),
    },
  });
  const text = await res.text();
  let data: unknown = {};
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      throw new Error(text);
    }
  }
  if (!res.ok) {
    const errObj = data as { error?: string };
    throw new Error(errObj?.error || `HTTP ${res.status}`);
  }
  return data as T;
}

export const api = {
  getEnv: () => requestJson<EnvironmentReport>("/api/env"),
  getState: () => requestJson<AppStateSnapshot>("/api/state"),
  syncAll: () => requestJson<AppStateSnapshot>("/api/sync", { method: "POST" }),
  installCli: () =>
    requestJson<{ ok: boolean; logs: string[] }>("/api/env/install-cli", {
      method: "POST",
    }),
  generateSshKey: () =>
    requestJson<{ ok: boolean; path: string; message: string }>(
      "/api/env/ssh-keygen",
      { method: "POST" },
    ),
  adoptAccount: (label?: string) =>
    requestJson<AppStateSnapshot>("/api/accounts/adopt", {
      method: "POST",
      body: JSON.stringify({ label }),
    }),
  beginAddAccount: () =>
    requestJson<{ flowId: string; authUrl: string }>(
      "/api/accounts/begin-add",
      { method: "POST" },
    ),
  submitAddCode: (flowId: string, code: string, label?: string) =>
    requestJson<AppStateSnapshot>("/api/accounts/submit-code", {
      method: "POST",
      body: JSON.stringify({ flowId, code, label }),
    }),
  cancelAddAccount: () =>
    requestJson<AppStateSnapshot>("/api/accounts/cancel-add", {
      method: "POST",
    }),
  useAccount: (id: string) =>
    requestJson<AppStateSnapshot>(`/api/accounts/${encodeURIComponent(id)}/use`, {
      method: "POST",
    }),
  removeAccount: (id: string) =>
    requestJson<AppStateSnapshot>(`/api/accounts/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  refreshUsage: () =>
    requestJson<AppStateSnapshot>("/api/accounts/refresh-usage", {
      method: "POST",
    }),
  setSecret: (name: string, value: string) =>
    requestJson<{ ok: boolean }>(`/api/secrets/${encodeURIComponent(name)}`, {
      method: "POST",
      body: JSON.stringify({ value }),
    }),
  deleteSecret: (name: string) =>
    requestJson<{ ok: boolean }>(`/api/secrets/${encodeURIComponent(name)}`, {
      method: "DELETE",
    }),
  provisionSession: (spec: ProvisionSpec) =>
    requestJson<SessionInfo>("/api/sessions", {
      method: "POST",
      body: JSON.stringify(spec),
    }),
  stopSession: (params: {
    sessionName?: string;
    endpoint?: string;
    accountId?: string;
  }) =>
    requestJson<AppStateSnapshot>("/api/sessions/stop", {
      method: "POST",
      body: JSON.stringify(params),
    }),
  extendWatchdog: (sessionName: string, minutes = 120) =>
    requestJson<AppStateSnapshot>(
      `/api/sessions/${encodeURIComponent(sessionName)}/extend`,
      {
        method: "POST",
        body: JSON.stringify({ minutes }),
      },
    ),
  reattachSessions: (sessionName?: string) =>
    requestJson<AppStateSnapshot>("/api/sessions/reattach", {
      method: "POST",
      body: JSON.stringify({ sessionName }),
    }),
  openLocalTunnel: (params: {
    sessionName: string;
    vmPort: number;
    localPort?: number;
  }) =>
    requestJson<LocalTunnel>("/api/tunnels/local", {
      method: "POST",
      body: JSON.stringify(params),
    }),
  closeLocalTunnel: (id: string) =>
    requestJson<AppStateSnapshot>(
      `/api/tunnels/local/${encodeURIComponent(id)}`,
      { method: "DELETE" },
    ),
  inspectHf: (params: {
    repo: string;
    revision?: string;
    lazyMode?: string;
    quant?: string;
    ctx?: number;
    kv?: string;
    mmproj?: string;
  }) => {
    const q = new URLSearchParams();
    q.set("repo", params.repo);
    if (params.revision) q.set("revision", params.revision);
    if (params.lazyMode) q.set("lazy_mode", params.lazyMode);
    if (params.quant) q.set("quant", params.quant);
    if (params.ctx !== undefined) q.set("ctx", String(params.ctx));
    if (params.kv) q.set("kv", params.kv);
    if (params.mmproj) q.set("mmproj", params.mmproj);
    return requestJson<HfRepoInspection>(`/api/hf/inspect?${q.toString()}`);
  },
  searchHf: (query: string) =>
    requestJson<{ models: Array<{ id: string; downloads: number; likes: number }> }>(
      `/api/hf/search?q=${encodeURIComponent(query)}`,
    ),
  importPlugin: (sourceDir: string) =>
    requestJson<PluginManifest>("/api/plugins/import", {
      method: "POST",
      body: JSON.stringify({ sourceDir }),
    }),
  startRun: (req: RunStartRequest) =>
    requestJson<PluginRun>("/api/runs", {
      method: "POST",
      body: JSON.stringify(req),
    }),
  cancelRun: (runId: string, deploymentOnly = false) => {
    const path = `/api/runs/${encodeURIComponent(runId)}/cancel`;
    return requestJson<AppStateSnapshot>(deploymentOnly ? `${path}?deploymentOnly=true` : path, {
      method: "POST",
    });
  },
  updateSettings: (patch: Partial<AppSettings>) =>
    requestJson<AppSettings>("/api/settings", {
      method: "PATCH",
      body: JSON.stringify(patch),
    }),
};

export function pickText(
  loc: LocalizedText | undefined,
  lang: "zh-CN" | "en",
): string {
  if (!loc) return "";
  if (lang === "zh-CN") {
    return loc["zh-CN"] || loc.en || "";
  }
  return loc.en || loc["zh-CN"] || "";
}

export function formatBytes(bytes: number): string {
  if (bytes <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let idx = 0;
  let val = bytes;
  while (val >= 1000 && idx < units.length - 1) {
    val /= 1000;
    idx += 1;
  }
  return `${val.toFixed(idx >= 2 ? 1 : 0)} ${units[idx]}`;
}

export function formatCountdown(deadlineEpoch: number | null | undefined): string {
  if (!deadlineEpoch) return "未设置定时";
  const diff = Math.max(0, Math.floor(deadlineEpoch - Date.now() / 1000));
  if (diff === 0) return "即将停机";
  const h = Math.floor(diff / 3600);
  const m = Math.floor((diff % 3600) / 60);
  if (h > 0) return `${h}h ${m}m`;
  return `${m}m`;
}
