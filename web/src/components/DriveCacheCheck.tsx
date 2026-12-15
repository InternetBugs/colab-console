import { useState } from "react";
import { HardDrive } from "lucide-react";
import { formatBytes, requestJson } from "../api";
import type { Template } from "../console";
import { errorText } from "./WorkbenchNotice";

const labels = {
  verified: "SHA-256 一致",
  present: "已找到，加载时校验",
  missing: "缺失",
  mismatch: "大小或校验值有误",
};

interface CacheReport {
  total: number;
  free: number;
  checks: { path: string; status: keyof typeof labels; size: number; required: boolean }[];
}

interface Props {
  draft: Template;
  account?: { email: string; id: string };
  selectAccount: (id: string) => void;
}

export function DriveCacheCheck({ draft, account, selectAccount }: Props) {
  const { filename, drive_source, model_url, models_json, loras_json, checkpoint_url } = draft.inputs;
  const model = {
    pluginId: draft.pluginId, repo: draft.repo.trim(), revision: draft.revision.trim(),
    filename: String(filename || "").trim(), drive_source: String(drive_source || "").trim(),
    model_url: String(model_url || "").trim(), models_json, loras_json, checkpoint_url,
  };
  const body = JSON.stringify({ accountId: account?.id, model });
  const [result, setResult] = useState<{ body: string; report?: CacheReport; error?: string }>();
  const [checking, setChecking] = useState(false);
  const report = result?.body === body ? result.report : undefined;
  const missing = report?.checks.filter(item => item.status === "missing" || item.status === "mismatch") ?? [];
  const downloads = missing.filter(item => !item.required);
  const bytes = downloads.reduce((sum, item) => sum + item.size, 0);

  async function check() {
    if (!account || checking) return;
    selectAccount(account.id);
    setChecking(true);
    setResult(undefined);
    try {
      const report = await requestJson<CacheReport>("/api/drive/cloud/check", { method: "POST", body });
      setResult({ body, report });
    } catch (error) {
      setResult({ body, error: errorText(error) });
    } finally {
      setChecking(false);
    }
  }

  return (
    <div className="wb-fit wb-stack">
      <div className="wb-wrap">
        <button type="button" disabled={checking || !account} onClick={check}>
          <HardDrive size={15} />{checking ? "正在核对文件…" : "检查 Drive 缓存"}
        </button>
        {account && <small className="break-all">{account.email} · 使用此账号检查并部署</small>}
        <a href="#drive" target="_blank" rel="noreferrer">管理 Drive</a>
      </div>
      {result?.body === body && result.error && <p role="alert" className="text-[var(--danger)]">{result.error}</p>}
      {report && <>
        <div className="wb-wrap" role="status">
          <strong>找到 {report.checks.length - missing.length} / {report.checks.length} 个模型文件</strong>
          {report.total > 0 && <small>可用 {formatBytes(report.free)}</small>}
          {bytes > 0 && <small>待下载{downloads.some(item => !item.size) ? "至少 " : " "}{formatBytes(bytes)}</small>}
        </div>
        <ul className="space-y-1">
          {report.checks.map(item => (
            <li className="flex flex-wrap justify-between gap-2" key={item.path}>
              <span title={item.path} className="min-w-0 flex-1 basis-48 break-all">{item.path.split("/").pop()}</span>
              <span className={missing.includes(item) ? "text-[var(--danger)]" : "text-[var(--accent)]"}>{labels[item.status]}</span>
            </li>
          ))}
        </ul>
        {missing.some(item => item.required) && <p role="alert">请先在 Drive 补齐指定文件或更正路径。</p>}
        {draft.inputs.drive_cache && report.total > 0 && bytes > report.free &&
          <p role="alert" className="text-[var(--danger)]">Drive 可用空间不足，建议先清理文件。</p>}
        {!draft.inputs.drive_cache && !drive_source &&
          <small>勾选「缓存模型到 Google Drive」后，部署时才会复用或写入缓存。</small>}
        {draft.pluginId === "llama-cpp" && draft.inputs.mmproj !== "none" &&
          <small>本次只核对主模型及其分片，视觉投影文件由实例加载时选择。</small>}
      </>}
    </div>
  );
}
