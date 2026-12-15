import { useEffect, useState } from "react";
import { Copy, KeyRound, Trash2 } from "lucide-react";
import { requestJson } from "../api";
import { runLabel, type ConsoleInfo, type Stats } from "../console";

const scopes = {
  all: "全部推理",
  chat: "语言模型",
  images: "图片生成",
  "console:read": "面板只读",
  "console:manage": "面板管理",
};
type Key = {
  id: string;
  label: string;
  scope: keyof typeof scopes;
  expires: number;
  requests: number;
  lastUsed: number;
};
function date(seconds: number) {
  return new Date(seconds * 1000).toLocaleString("zh-CN", { hour12: false });
}

function CopyValue({ value }: { value: string }) {
  const [status, setStatus] = useState("复制");
  async function copy() {
    try {
      await navigator.clipboard.writeText(value);
      setStatus("已复制");
    } catch {
      setStatus("请手动复制");
    }
    setTimeout(() => setStatus("复制"), 2500);
  }
  return (
    <div className="cc-entry">
      <code className="cc-grow">{value}</code>
      <button type="button" className="cc-btn" onClick={copy}>
        <Copy />
        {status}
      </button>
    </div>
  );
}

export function KeysPage({ info }: { info: ConsoleInfo }) {
  const [keys, setKeys] = useState<Key[]>([]);
  const [scope, setScope] = useState<Key["scope"]>("all");
  const [issued, setIssued] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const panelUrl = info.apiUrl + "/v1/console";
  const load = () => requestJson<Key[]>("/api/keys").then(setKeys);
  useEffect(() => {
    load().catch((e) => setError(e.message));
  }, []);
  async function act(fn: () => Promise<void>) {
    setBusy(true);
    setError("");
    try {
      await fn();
      await load();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <div className="cc-stack">
      <div className="cc-formgrid">
        <section className="cc-panel cc-stack">
          <h2>面板 API</h2>
          <CopyValue value={panelUrl} />
          <p className="cc-muted">用面板密钥查询余额、查看部署进度或管理实例。</p>
          <details>
            <summary>查看状态的调用示例</summary>
            <p className="cc-muted">先将面板密钥存入环境变量 CC_PANEL_KEY。</p>
            <p>PowerShell</p>
            <CopyValue value={`Invoke-RestMethod "${panelUrl}/state" -Headers @{Authorization="Bearer $env:CC_PANEL_KEY"}`} />
            <p>Shell</p>
            <CopyValue value={`curl -sS -H "Authorization: Bearer $CC_PANEL_KEY" "${panelUrl}/state"`} />
          </details>
        </section>
        <section className="cc-panel cc-stack">
          <h2>OpenAI 兼容接口</h2>
          <CopyValue value={info.apiUrl + "/v1"} />
          <p className="cc-muted">用推理密钥调用模型。通过 GET /v1/models 查询当前就绪模型。</p>
        </section>
      </div>
      <form
        className="cc-panel cc-stack"
        onSubmit={(e) => {
          e.preventDefault();
          const form = e.currentTarget;
          const body = Object.fromEntries(new FormData(form));
          void act(async () => {
            const expires = body.expires ? Math.floor(new Date(String(body.expires)).getTime() / 1000) : 0;
            const { key } = await requestJson<{ key: string }>("/api/keys", {
              method: "POST",
              body: JSON.stringify({ ...body, expires }),
            });
            setIssued(key);
            form.reset();
          });
        }}
      >
        <h2>创建密钥</h2>
        <div className="cc-formgrid">
          <label className="cc-field">
            名称
            <input name="label" required maxLength={120} placeholder="例如，笔记本电脑" />
          </label>
          <label className="cc-field">
            使用权限
            <select
              name="scope"
              value={scope}
              disabled={busy || !!issued}
              onChange={(event) => setScope(event.target.value as Key["scope"])}
            >
              {Object.entries(scopes).map(([key, value]) => (
                <option value={key} key={key}>
                  {value}
                </option>
              ))}
            </select>
          </label>
          <label className="cc-field">
            过期时间（留空长期有效）
            <input type="datetime-local" name="expires" />
          </label>
        </div>
        {scope === "console:read" && (
          <p className="cc-muted">可查看账号余额、实例、模板、部署进度和用量统计。</p>
        )}
        {scope === "console:manage" && (
          <p className="cc-warning">可查看面板、切换账号、部署模型、申请和释放实例。申请实例会消耗 CU。</p>
        )}
        <div className="cc-actions">
          <button className="cc-btn primary" disabled={busy || !!issued}>
            <KeyRound />
            生成密钥
          </button>
        </div>
        {issued && (
          <div className="cc-stack">
            <p>已生成「{scopes[scope]}」密钥。完整密钥仅显示这一次，请复制保存。</p>
            <CopyValue value={issued} />
            <div>
              <button type="button" className="cc-btn" onClick={() => setIssued("")}>
                已保存，关闭
              </button>
            </div>
          </div>
        )}
        {error && (
          <p className="cc-error" role="alert">
            {error}
          </p>
        )}
      </form>
      <section className="cc-panel cc-stack">
        <h2>已有密钥 · {keys.length}</h2>
        {keys.map((k) => (
          <div className="cc-entry" key={k.id}>
            <div className="cc-grow">
              <strong>
                {k.label} · {scopes[k.scope]}
              </strong>
              <p className="cc-muted">
                {k.id}…　{!k.expires ? "长期有效" : `${date(k.expires)} 到期`} · {k.requests} 次请求
                {k.lastUsed > 0 && ` · 上次 ${date(k.lastUsed)}`}
              </p>
            </div>
            <button
              type="button"
              className="cc-btn danger"
              disabled={busy}
              onClick={() => {
                if (confirm(`立即撤销 ${k.label}？`))
                  void act(async () => {
                    await requestJson(`/api/keys/${k.id}`, { method: "DELETE" });
                    if (issued.startsWith(k.id)) setIssued("");
                  });
              }}
            >
              <Trash2 />
              撤销
            </button>
          </div>
        ))}
      </section>
    </div>
  );
}

export function HistoryPage({ stats, notices }: { stats: Stats; notices: boolean }) {
  const [logs, setLogs] = useState<Record<string, string>>({});
  async function show(id: string) {
    try {
      const { logs } = await requestJson<{ logs: string }>(`/api/logs/${id}`);
      setLogs((old) => ({ ...old, [id]: logs || "暂无日志" }));
    } catch (e) {
      setLogs((old) => ({ ...old, [id]: (e as Error).message }));
    }
  }
  return (
    <div className="cc-stack">
      <div className="cc-actions">
        <a className={`cc-btn ${!notices ? "primary" : ""}`} href="#history">
          用量与部署
        </a>
        <a className={`cc-btn ${notices ? "primary" : ""}`} href="#history/notices">
          站内通知
        </a>
      </div>
      {notices ? (
        <section className="cc-panel cc-stack">
          <h2>最近 30 天</h2>
          {!stats.notices.length && <p className="cc-muted">暂无通知</p>}
          {stats.notices.map((n) => (
            <div key={n.id}>
              <small className="cc-muted">{date(n.created)}</small>
              <p>{n.message}</p>
            </div>
          ))}
        </section>
      ) : (
        <>
          <section className="cc-panel cc-stack">
            <h2>每日用量</h2>
            <div className="cc-table">
              <table>
                <thead>
                  <tr>
                    <th>日期</th>
                    <th>消耗 CU</th>
                    <th>请求数</th>
                    <th>输入 Token</th>
                    <th>输出 Token</th>
                  </tr>
                </thead>
                <tbody>
                  {stats.daily.map((d) => (
                    <tr key={d.day}>
                      <td>{d.day}</td>
                      <td>{d.cu.toFixed(2)}</td>
                      <td>{d.requests}</td>
                      <td>{d.prompt}</td>
                      <td>{d.completion}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            <p className="cc-muted">消耗按账号余额变化估算，包含同账号的其他 Colab 活动。</p>
          </section>
          <section className="cc-panel cc-stack">
            <h2>部署记录</h2>
            {stats.deployments.length === 0 && <p className="cc-muted">暂无部署记录</p>}
            {stats.deployments.map((d) => (
              <details
                key={d.id}
                onToggle={(e) => {
                  if (e.currentTarget.open) void show(d.id);
                }}
              >
                <summary>
                  {d.model} · {d.gpu} · {runLabel[d.state] || d.state}　{date(d.started)}
                </summary>
                <div className="cc-details">
                  <p>
                    加载耗时<strong>{d.loadMs ? `${(d.loadMs / 1000).toFixed(1)} 秒` : "—"}</strong>
                  </p>
                  <p>
                    峰值显存采样<strong>{d.vram ? `${d.vram} MiB` : "—"}</strong>
                  </p>
                  <p>
                    实例累计<strong>{d.cu.toFixed(2)} CU</strong>
                  </p>
                  <p>
                    生成速度
                    <strong>
                      {d.tps ? `${d.tps} tok/s` : d.imageSeconds ? `${d.imageSeconds} 秒/张` : "—"}
                    </strong>
                  </p>
                </div>
                <p>{d.message}</p>
                <pre className="cc-log">{logs[d.id] || "读取中…"}</pre>
              </details>
            ))}
          </section>
        </>
      )}
    </div>
  );
}
