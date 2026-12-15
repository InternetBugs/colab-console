import { lazy, Suspense, useCallback, useEffect, useState } from "react";
import {
  Activity,
  Bell,
  Boxes,
  ChartNoAxesCombined,
  ChevronRight,
  CircleUserRound,
  Cloud,
  DownloadCloud,
  ExternalLink,
  HardDrive,
  Image,
  KeyRound,
  Layers3,
  LayoutDashboard,
  ListChecks,
  Menu,
  MessageCircle,
  Moon,
  PanelsTopLeft,
  RefreshCw,
  Settings2,
  Sun,
  X,
} from "lucide-react";
import { api, requestJson, type AppStateSnapshot } from "./api";
import { isDeploying, modelName, type ConsoleInfo, type Stats, type Template } from "./console";
import OverviewPage from "./pages/OverviewPage";
import SessionsPage from "./pages/SessionsPage";
import DeploymentsPage from "./pages/DeploymentsPage";
import AccountsPage from "./pages/AccountsPage";
import SettingsPage from "./pages/SettingsPage";
import { HistoryPage, KeysPage } from "./pages/Management";

const DeployPage = lazy(() => import("./pages/DeployPage"));
const PlaygroundPage = lazy(() => import("./pages/PlaygroundPage"));
const ImagesPage = lazy(() => import("./pages/ImagesPage"));
const DrivePage = lazy(() => import("./pages/DrivePage"));
const Updates = lazy(() => import("./pages/Updates"));
const navigation = [
  ["overview", "概览", LayoutDashboard],
  ["sessions", "运行实例", Activity],
  ["deployments", "部署任务", ListChecks],
  ["market", "模型市场", Boxes],
  ["templates", "我的模板", PanelsTopLeft],
  ["chat", "对话", MessageCircle],
  ["images", "图片工作台", Image],
  ["drive", "Drive 缓存", HardDrive],
  ["keys", "API 密钥", KeyRound],
  ["history", "用量与日志", ChartNoAxesCombined],
  ["accounts", "账号管理", CircleUserRound],
  ["settings", "设置", Settings2],
  ["updates", "版本更新", DownloadCloud],
] as const;

export default function App() {
  const [route, setRoute] = useState(location.hash.slice(1));
  const [menu, setMenu] = useState(false);
  const [dark, setDark] = useState(document.documentElement.classList.contains("dark"));
  const [state, setState] = useState<AppStateSnapshot>();
  const [info, setInfo] = useState<ConsoleInfo>();
  const [stats, setStats] = useState<Stats>({ daily: [], deployments: [], notices: [] });
  const [templates, setTemplates] = useState<Template[]>([]);
  const [error, setError] = useState("");
  const [connected, setConnected] = useState(false);
  const [syncing, setSyncing] = useState(false);
  const [slug, initialId] = route.split(/[/?]/);
  const [page, title] = navigation.find(([id]) => id === slug) ?? navigation[0];
  const reload = useCallback(async () => {
    await Promise.all([
      requestJson<Template[]>("/api/templates").then(setTemplates),
      requestJson<ConsoleInfo>("/api/console").then(setInfo),
      requestJson<Stats>("/api/stats").then(setStats),
    ]);
  }, []);
  useEffect(() => {
    function navigate() {
      setRoute(location.hash.slice(1));
      setMenu(false);
      window.scrollTo(0, 0);
    }
    const events = new EventSource("/api/events");
    events.addEventListener("state", (e) => {
      setState(JSON.parse(e.data));
      setConnected(true);
    });
    events.onerror = () => setConnected(false);
    api
      .getState()
      .then(setState)
      .catch((e) => setError(e.message));
    window.addEventListener("hashchange", navigate);
    return () => {
      events.close();
      window.removeEventListener("hashchange", navigate);
    };
  }, []);
  useEffect(() => {
    reload().catch((e) => setError(e.message));
    const timer = setInterval(() => {
      if (!document.hidden)
        requestJson<Stats>("/api/stats")
          .then(setStats)
          .catch((e) => setError(e.message));
    }, 15000);
    return () => clearInterval(timer);
  }, [reload, page]);
  async function sync() {
    setSyncing(true);
    try {
      setState(await api.syncAll());
      await reload();
      setError("");
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setSyncing(false);
    }
  }
  function toggleTheme() {
    document.documentElement.classList.toggle("dark", !dark);
    localStorage.setItem("theme", dark ? "light" : "dark");
    setDark(!dark);
  }
  const active = state?.accounts.find((a) => a.isActive || a.id === state.activeAccountId);
  const deploying = state?.runs.filter(isDeploying).length ?? 0;
  const current = state?.runs.find((r) => r.state === "ready");
  const imageMode = current?.pluginId === "comfyui";
  function view() {
    if (!state || !info) return <p className="cc-muted">正在连接控制台…</p>;
    switch (page) {
      case "market":
      case "templates":
        return <DeployPage key={route} {...{ state, templates, mode: page, reload, initialId }} />;
      case "sessions":
        return <SessionsPage {...{ state, info }} />;
      case "deployments":
        return <DeploymentsPage {...{ state, info }} />;
      case "chat":
        return <PlaygroundPage model={imageMode ? "" : modelName(current)} />;
      case "images":
        return (
          <>
            <div className="cc-toolbar">
              <a className="cc-btn" target="_blank" rel="noreferrer" href={info.comfyUrl}>
                打开 ComfyUI <ExternalLink />
              </a>
            </div>
            <ImagesPage model={imageMode ? modelName(current) : ""} />
          </>
        );
      case "drive":
        return <DrivePage state={state} />;
      case "keys":
        return <KeysPage info={info} />;
      case "history":
        return <HistoryPage stats={stats} notices={initialId === "notices"} />;
      case "accounts":
        return <AccountsPage state={state} />;
      case "settings":
        return <SettingsPage {...{ state, info, reload }} />;
      case "updates":
        return <Updates />;
      default:
        return <OverviewPage {...{ state, stats, templates, info }} />;
    }
  }
  return (
    <div className="cc-shell">
      {menu && <button className="cc-backdrop" aria-label="收起菜单" onClick={() => setMenu(false)} />}
      <aside className={`cc-rail ${menu ? "open" : ""}`}>
        <a className="cc-brand" href="#overview" onClick={() => setMenu(false)}>
          <span>
            <Layers3 size={22} />
          </span>
          Colab Console
        </a>
        <nav>
          {navigation.map(([id, label, Icon]) => (
            <div key={id}>
              {id === "market" && <div className="cc-group">模型与应用</div>}
              {id === "drive" && <div className="cc-group">资源管理</div>}
              {id === "accounts" && <div className="cc-group">系统</div>}
              <a
                href={`#${id}`}
                aria-current={page === id ? "page" : undefined}
                onClick={() => setMenu(false)}
              >
                <Icon size={18} />
                {label}
                {id === "sessions" && !!state?.sessions.length && <small>{state.sessions.length}</small>}
                {id === "deployments" && deploying > 0 && <small>{deploying}</small>}
              </a>
            </div>
          ))}
        </nav>
        <a href="#accounts" className="cc-account" onClick={() => setMenu(false)}>
          <span className="cc-avatar">
            {active ? active.email.slice(0, 1).toUpperCase() : <Cloud size={18} />}
          </span>
          <div>
            <strong>{active?.label || active?.email || "连接 Google"}</strong>
            <small>
              {active ? (active.usage ? `${active.usage.balance.toFixed(1)} CU` : "等待同步") : "账号管理"}
            </small>
          </div>
          <ChevronRight size={16} />
        </a>
      </aside>
      <main className="cc-main">
        <header className="cc-top">
          <button className="cc-icon cc-menu" aria-label="导航" onClick={() => setMenu(true)}>
            <Menu />
          </button>
          <h1>{title}</h1>
          <span className="cc-spacer" />
          <span className="cc-online">
            <i className={`cc-dot ${connected ? "on" : ""}`} />
            {connected ? "实时连接" : "正在重连"}
          </span>
          <button className="cc-icon" title="同步账号与实例" disabled={syncing} onClick={sync}>
            <RefreshCw className={syncing ? "animate-spin" : ""} />
          </button>
          <a className="cc-icon" title="通知" href="#history/notices">
            <Bell />
          </a>
          <button className="cc-icon" title="切换明暗主题" onClick={toggleTheme}>
            {dark ? <Sun /> : <Moon />}
          </button>
        </header>
        <div className="cc-body">
          {error && (
            <div className="cc-error" role="alert">
              {error}
              <button className="cc-icon" onClick={() => setError("")}>
                <X />
              </button>
            </div>
          )}
          {state?.costGuardAlerts.map((text) => (
            <div className="cc-warning" key={text}>
              {text}
            </div>
          ))}
          <Suspense fallback={<p className="cc-muted">加载中…</p>}>{view()}</Suspense>
        </div>
      </main>
    </div>
  );
}
