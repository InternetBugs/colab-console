import type { Accelerator, PluginRun } from "./types";

export interface Template {
  id: string;
  name: string;
  alias: string;
  description: string;
  gpu: Accelerator;
  sizeGB: number;
  released: string;
  gated: boolean;
  repo: string;
  revision: string;
  pluginId: string;
  inputs: Record<string, string | number | boolean>;
  favorite?: boolean;
  builtin?: boolean;
  workflow?: Record<string, unknown>;
  editWorkflow?: Record<string, unknown>;
  mapping?: Record<string, string>;
  editMapping?: Record<string, string>;
  fallbackDownload?: boolean;
}

export interface Preferences {
  concurrency: number;
  retentionDays: number;
  transport: "auto" | "ssh" | "task";
  telegramChat: string;
  webhook: boolean;
}

export interface ConsoleInfo {
  apiUrl: string;
  comfyUrl: string;
  mcp: boolean;
  access: boolean;
  version: string;
  preferences: Preferences;
}

export interface Stats {
  daily: { day: string; cu: number; requests: number; prompt: number; completion: number }[];
  deployments: {
    id: string;
    model: string;
    state: string;
    started: number;
    gpu: string;
    loadMs: number;
    vram: number;
    cu: number;
    message: string;
    tps: number | null;
    imageSeconds: number | null;
  }[];
  notices: { id: number; created: number; message: string }[];
}

export const runLabel: Record<string, string> = {
  starting: "正在启动",
  running: "部署中",
  ready: "已就绪",
  failed: "部署失败",
  cancelled: "已停止",
  stopped: "已停止",
  lost: "连接丢失",
};

export function modelName(run?: PluginRun) {
  if (!run) return "";
  return String(
    run.inputs.alias || run.outputs.model_id || run.inputs.model || run.inputs.repo || run.pluginId,
  );
}

export function localDate(date = new Date()) {
  return new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 10);
}
