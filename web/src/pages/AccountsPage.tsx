import { useState } from "react";
import { Check, ExternalLink, KeyRound, Plus, RefreshCw, Trash2 } from "lucide-react";
import { api, type AppStateSnapshot } from "../api";

export default function AccountsPage({ state }: { state: AppStateSnapshot }) {
  const [pending, setPending] = useState<{ flowId: string; authUrl: string } | null>(null);
  const flow = state.pendingAdd || pending;
  const [code, setCode] = useState("");
  const [label, setLabel] = useState("");
  const [token, setToken] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function act(fn: () => Promise<unknown>) {
    setBusy(true);
    setError("");
    try {
      await fn();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <div className="cc-stack">
      {error && (
        <div className="cc-error" role="alert">
          {error}
        </div>
      )}
      <section className="cc-panel cc-stack">
        <div className="cc-row">
          <h2>Google 账号</h2>
          <button className="cc-btn" disabled={busy} onClick={() => act(api.refreshUsage)}>
            <RefreshCw />
            更新余额
          </button>
        </div>
        {state.accounts.map((acc) => (
          <div className="cc-entry" key={acc.id}>
            <div className="cc-grow">
              <strong>{acc.label || acc.email}</strong>
              <p className="cc-muted">
                {acc.label && `${acc.email} · `}
                {acc.tier} · {acc.usage ? `${acc.usage.balance.toFixed(2)} CU` : "等待同步"}
              </p>
              {(acc.error || acc.usage?.error) && <small>{acc.error || acc.usage?.error}</small>}
            </div>
            {acc.isActive ? (
              <span className="cc-tag">
                <Check size={14} />
                正在使用
              </span>
            ) : (
              <button className="cc-btn" disabled={busy} onClick={() => act(() => api.useAccount(acc.id))}>
                切换
              </button>
            )}
            <button
              className="cc-icon"
              title="移除账号"
              disabled={busy}
              onClick={() => {
                if (confirm(`从控制台移除 ${acc.email} 的凭据？`)) void act(() => api.removeAccount(acc.id));
              }}
            >
              <Trash2 />
            </button>
          </div>
        ))}
        {flow ? (
          <form
            className="cc-stack"
            onSubmit={(e) => {
              e.preventDefault();
              void act(async () => {
                await api.submitAddCode(flow.flowId, code.trim(), label.trim());
                setCode("");
                setPending(null);
                setLabel("");
              });
            }}
          >
            <a className="cc-link" href={flow.authUrl} target="_blank" rel="noreferrer">
              打开 Google 授权页 <ExternalLink />
            </a>
            <label className="cc-field">
              授权码
              <input
                type="password"
                autoComplete="off"
                value={code}
                onChange={(e) => setCode(e.target.value)}
                required
                placeholder="粘贴授权页返回的代码"
              />
            </label>
            <label className="cc-field">
              备注名（可选）
              <input value={label} onChange={(e) => setLabel(e.target.value)} />
            </label>
            <div className="cc-actions">
              <button disabled={busy} className="cc-btn primary">
                完成授权
              </button>
              <button
                type="button"
                className="cc-btn"
                disabled={busy}
                onClick={() =>
                  act(async () => {
                    await api.cancelAddAccount();
                    setPending(null);
                    setCode("");
                  })
                }
              >
                取消
              </button>
            </div>
          </form>
        ) : (
          <div className="cc-actions">
            <button
              className="cc-btn primary"
              disabled={busy}
              onClick={() => act(async () => setPending(await api.beginAddAccount()))}
            >
              <Plus />
              添加 Google 账号
            </button>
            <button className="cc-btn" disabled={busy} onClick={() => act(() => api.adoptAccount())}>
              导入服务器 CLI 登录
            </button>
          </div>
        )}
      </section>
      <form
        className="cc-panel cc-stack"
        onSubmit={(e) => {
          e.preventDefault();
          void act(async () => {
            await api.setSecret("hf_token", token.trim());
            setToken("");
          });
        }}
      >
        <div className="cc-row">
          <h2>Hugging Face</h2>
          <span className="cc-tag">{state.hasHfToken ? "已保存" : "未配置"}</span>
        </div>
        <label className="cc-field">
          模型下载令牌
          <input
            type="password"
            autoComplete="new-password"
            value={token}
            onChange={(e) => setToken(e.target.value)}
            placeholder="hf_…"
            required
          />
        </label>
        <div className="cc-actions">
          <button className="cc-btn primary" disabled={busy || !token.trim()}>
            <KeyRound />
            保存令牌
          </button>
          {state.hasHfToken && (
            <button
              type="button"
              className="cc-btn danger"
              disabled={busy}
              onClick={() => {
                if (confirm("移除 Hugging Face 令牌？")) void act(() => api.deleteSecret("hf_token"));
              }}
            >
              移除
            </button>
          )}
          <a
            className="cc-link"
            href="https://huggingface.co/settings/tokens"
            target="_blank"
            rel="noreferrer"
          >
            获取读取令牌 <ExternalLink />
          </a>
        </div>
      </form>
    </div>
  );
}
