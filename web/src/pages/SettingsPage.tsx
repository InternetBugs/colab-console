import { useEffect, useState } from "react";
import { Check, Save } from "lucide-react";
import { api, requestJson, type AppStateSnapshot, type EnvironmentReport } from "../api";
import type { ConsoleInfo, Preferences } from "../console";

export default function SettingsPage({
  state,
  info,
  reload,
}: {
  state: AppStateSnapshot;
  info: ConsoleInfo;
  reload: () => Promise<void>;
}) {
  const [preferences, setPreferences] = useState(info.preferences);
  const [settings, setSettings] = useState(state.settings);
  const [telegram, setTelegram] = useState("");
  const [webhook, setWebhook] = useState("");
  const [env, setEnv] = useState<EnvironmentReport>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  useEffect(() => {
    api
      .getEnv()
      .then(setEnv)
      .catch((e) => setError(e.message));
  }, []);
  async function act(fn: () => Promise<string>) {
    setBusy(true);
    setError("");
    setMessage("");
    try {
      setMessage(await fn());
      setEnv(await api.getEnv());
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  async function save() {
    if (telegram.trim()) {
      await api.setSecret("telegram_token", telegram.trim());
      setTelegram("");
    }
    if (webhook.trim()) {
      await api.setSecret("webhook_url", webhook.trim());
      setWebhook("");
    }
    await api.updateSettings(settings);
    await requestJson("/api/preferences", { method: "PUT", body: JSON.stringify(preferences) });
    await reload();
    return "已保存设置";
  }
  const limits = [
    ["defaultIdleStopMinutes", "闲置后释放（分钟）"],
    ["defaultAutoStopMinutes", "运行时长提醒（分钟）"],
    ["spendCapCu", "单次消耗提醒（CU）"],
    ["balanceFloorCu", "低余额提醒（CU）"],
    ["trialBudgetCu", "新实例试用预算（CU）"],
  ] as const;
  return (
    <form
      className="cc-stack"
      onSubmit={(e) => {
        e.preventDefault();
        void act(save);
      }}
    >
      <section className="cc-panel cc-stack">
        <h2>实例与预算</h2>
        <div className="cc-formgrid">
          {limits.map(([key, title]) => (
            <label key={key} className="cc-field">
              {title}
              <input
                type="number"
                min={0}
                step={key.endsWith("Cu") ? 0.1 : 1}
                required
                value={settings[key]}
                onChange={(e) => setSettings({ ...settings, [key]: Number(e.target.value) })}
              />
            </label>
          ))}
        </div>
        <p className="cc-muted">
          填 0
          可关闭对应规则。试用预算按新实例申请时的账号余额和费率估算，到达预算后尝试释放。用量同步有延迟，同账号其他任务也会影响估算。
        </p>
      </section>
      <section className="cc-panel cc-stack">
        <h2>推理与存储</h2>
        <div className="cc-formgrid">
          <label className="cc-field">
            请求并发数
            <input
              type="number"
              min={1}
              max={16}
              required
              value={preferences.concurrency}
              onChange={(e) => setPreferences({ ...preferences, concurrency: Number(e.target.value) })}
            />
          </label>
          <label className="cc-field">
            图片保留天数（0 为长期保存）
            <input
              type="number"
              min={0}
              max={3650}
              required
              value={preferences.retentionDays}
              onChange={(e) => setPreferences({ ...preferences, retentionDays: Number(e.target.value) })}
            />
          </label>
          <label className="cc-field">
            推理传输
            <select
              value={preferences.transport}
              onChange={(e) =>
                setPreferences({ ...preferences, transport: e.target.value as Preferences["transport"] })
              }
            >
              <option value="auto">优先实时连接，CLI 任务备用</option>
              <option value="ssh">SSH 实时连接</option>
              <option value="task">CLI 任务</option>
            </select>
          </label>
          <label className="cc-field">
            模型下载源
            <select
              value={settings.hfEndpoint}
              onChange={(e) =>
                setSettings({ ...settings, hfEndpoint: e.target.value as typeof settings.hfEndpoint })
              }
            >
              <option value="auto">自动</option>
              <option value="huggingface">Hugging Face</option>
              <option value="hf-mirror">HF Mirror</option>
            </select>
          </label>
        </div>
      </section>
      <section className="cc-panel cc-stack">
        <h2>通知</h2>
        <p className="cc-muted">站内提醒始终开启。清空聊天 ID 可停用 Telegram，密钥留空会沿用已保存的值。</p>
        <div className="cc-formgrid">
          <label className="cc-field">
            Telegram 聊天 ID
            <input
              value={preferences.telegramChat}
              onChange={(e) => setPreferences({ ...preferences, telegramChat: e.target.value.trim() })}
            />
          </label>
          <label className="cc-field">
            Bot Token
            <input
              type="password"
              autoComplete="new-password"
              value={telegram}
              onChange={(e) => setTelegram(e.target.value)}
            />
          </label>
          <label className="cc-field">
            Webhook 地址
            <input
              type="password"
              pattern="https://.+"
              placeholder="https://…"
              autoComplete="new-password"
              value={webhook}
              onChange={(e) => setWebhook(e.target.value)}
            />
          </label>
          <label className="cc-actions">
            <input
              type="checkbox"
              checked={preferences.webhook}
              onChange={(e) => setPreferences({ ...preferences, webhook: e.target.checked })}
            />
            开启 Webhook
          </label>
        </div>
      </section>
      <section className="cc-panel cc-stack">
        <h2>服务器环境</h2>
        <div className="cc-details">
          <p>
            Colab CLI<strong>{env?.colabVersion || (env?.colabFound ? "已安装" : "待检查")}</strong>
          </p>
          <p>
            SSH 密钥<strong>{env?.sshKeyFound ? "已配置" : "待配置"}</strong>
          </p>
          <p>
            访问方式<strong>{info.access ? "Cloudflare Access" : "仅本机"}</strong>
          </p>
          <p>
            本机 MCP<strong>{info.mcp ? env?.localMcpUrl : "已关闭"}</strong>
          </p>
        </div>
        <div className="cc-actions">
          {env && !env.colabFound && (
            <button
              className="cc-btn"
              disabled={busy}
              type="button"
              onClick={() =>
                act(async () => {
                  const res = await api.installCli();
                  return res.ok ? "安装成功" : res.logs.join("\n");
                })
              }
            >
              安装 Colab CLI
            </button>
          )}
          {env && !env.sshKeyFound && (
            <button
              className="cc-btn"
              disabled={busy}
              type="button"
              onClick={() => act(async () => (await api.generateSshKey()).message)}
            >
              生成 SSH 密钥
            </button>
          )}
        </div>
      </section>
      <div className="cc-actions cc-save">
        <button className="cc-btn primary" disabled={busy}>
          <Save />
          保存设置
        </button>
        {message && (
          <span className="cc-actions">
            <Check size={16} />
            {message}
          </span>
        )}
        {error && (
          <p className="cc-error" role="alert">
            {error}
          </p>
        )}
      </div>
    </form>
  );
}
