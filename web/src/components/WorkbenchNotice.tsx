import { AlertCircle, CheckCircle2, X } from "lucide-react";

export function uniqueId(): string {
  return crypto.randomUUID?.() ?? `${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

export function errorText(error: unknown) {
  return error instanceof Error ? error.message : String(error);
}

export async function request(path: string, method = "GET", body?: unknown, signal?: AbortSignal) {
  const response = await fetch(`/api/${path}`, {
    method,
    signal,
    headers: body === undefined ? undefined : { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    const text = await response.text();
    let detail = text;
    try {
      const { error, message } = JSON.parse(text);
      detail = error?.message || error || message || text;
    } catch {
      // A proxy can also return a plain text error.
    }
    throw new Error(detail || `请求失败（HTTP ${response.status}）`);
  }
  return response;
}

export function Notice({ error, message, close }: {
  error?: boolean;
  message: string;
  close?: () => void;
}) {
  const Icon = error ? AlertCircle : CheckCircle2;
  return (
    <div className={`wb-notice${error ? " wb-error" : ""}`} role={error ? "alert" : "status"}>
      <Icon size={16} />
      <span>{message}</span>
      {close && <button type="button" className="wb-icon" aria-label="关闭提示" onClick={close}><X size={15} /></button>}
    </div>
  );
}
