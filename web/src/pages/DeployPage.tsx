import {
  ArrowUpRight, Boxes, Cpu, Download, Heart, Image, Plus, RefreshCw, Search, Star, Trash2, X,
} from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { api, type Accelerator, type AppStateSnapshot, type PluginRun } from "../api";
import { TemplateEditor, accelerators, newTemplate } from "../components/TemplateEditor";
import { Notice, errorText, request, uniqueId } from "../components/WorkbenchNotice";
import type { Template } from "../console";
import "../workbench.css";

interface Props {
  state: AppStateSnapshot;
  templates: Template[];
  mode: "market" | "templates";
  reload: () => Promise<void>;
  initialId?: string;
}

type SearchResult = Awaited<ReturnType<typeof api.searchHf>>["models"][number];
const counts = new Intl.NumberFormat("zh-CN", { notation: "compact", maximumFractionDigits: 1 });

function HfSearch({ onSelect }: { onSelect: (id: string) => void }) {
  const [query, setQuery] = useState("");
  const [results, setResults] = useState<SearchResult[]>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const generation = useRef(0);

  async function search() {
    if (!query.trim() || busy) return;
    const id = ++generation.current;
    setBusy(true);
    setError("");
    try {
      const data = await api.searchHf(query.trim());
      if (id === generation.current) setResults(data.models ?? []);
    } catch (e) {
      if (id === generation.current) setError(errorText(e));
    } finally {
      if (id === generation.current) setBusy(false);
    }
  }

  function changeQuery(value: string) {
    generation.current++;
    setBusy(false);
    setQuery(value);
    setResults(undefined);
    setError("");
  }

  return (
    <section className="wb-panel wb-hf">
      <form className="wb-row" onSubmit={e => { e.preventDefault(); void search(); }}>
        <div className="wb-search">
          <Search size={17} />
          <input aria-label="搜索 Hugging Face" placeholder="搜索 Hugging Face 上的 GGUF 模型" value={query}
            onChange={e => changeQuery(e.target.value)} />
          {query && <button className="wb-icon" type="button" onClick={() => changeQuery("")} aria-label="清空搜索"><X size={16} /></button>}
        </div>
        <button className="wb-primary" disabled={busy || !query.trim()}>{busy ? "搜索中…" : "搜索"}</button>
      </form>
      {error && <Notice error message={error} />}
      {results?.length === 0 && <p className="wb-empty">没有匹配的 GGUF 仓库，试试模型名或作者名。</p>}
      {results?.map(item => (
        <button key={item.id} className="wb-result" onClick={() => onSelect(item.id)}>
          <span>{item.id}</span>
          <small><Download size={13} /> {counts.format(item.downloads)} <Heart size={13} /> {counts.format(item.likes)}</small>
          <ArrowUpRight size={16} />
        </button>
      ))}
    </section>
  );
}

export default function DeployPage(props: Props) {
  return <Catalog key={props.mode} {...props} />;
}

function Catalog({ state, templates, mode, reload, initialId }: Props) {
  const market = mode === "market";
  const [query, setQuery] = useState("");
  const [group, setGroup] = useState("全部");
  const [gpu, setGpu] = useState<Accelerator | "">("");
  const [draft, setDraft] = useState<Template>();
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [run, setRun] = useState<PluginRun>();
  const openedId = useRef<string>(undefined);
  const defaultPlugin = state.plugins.find(p => p.id === "llama-cpp") ?? state.plugins[0];

  useEffect(() => {
    if (!initialId) openedId.current = undefined;
    if (initialId && initialId !== openedId.current) {
      const template = templates.find(t => t.id === initialId);
      if (template) {
        openedId.current = initialId;
        setDraft(template);
      }
    }
  }, [initialId, templates]);

  const visible = templates.filter(t => {
    if (market) return t.builtin && (!gpu || t.gpu === gpu);
    if (group === "已收藏" && !t.favorite) return false;
    if (group === "我的模板" && t.builtin) return false;
    if (group === "内置" && !t.builtin) return false;
    return [t.name, t.repo, t.alias, t.description, t.pluginId, t.gpu]
      .join(" ").toLowerCase().includes(query.trim().toLowerCase());
  });

  async function action(name: string, perform: () => Promise<string>) {
    if (busy) return;
    setBusy(name);
    setError("");
    setNotice("");
    setRun(undefined);
    try {
      setNotice(await perform());
      try {
        await reload();
      } catch (e) {
        setError(`操作已完成，刷新列表失败。${errorText(e)}`);
      }
    } catch (e) {
      setError(errorText(e));
    } finally {
      setBusy("");
    }
  }

  function create(repo?: string) {
    const plugin = repo ? state.plugins.find(p => p.id === "llama-cpp") : defaultPlugin;
    if (!plugin) {
      setError(repo ? "请先安装 llama.cpp 插件。" : "请先安装部署插件。");
      return;
    }
    setError("");
    setDraft(newTemplate(plugin, gpu || plugin.provision.accelerator, repo));
  }

  function save(template: Template) {
    const saved = template.builtin
      ? { ...template, id: uniqueId(), builtin: false, favorite: false }
      : template;
    return action("save", async () => {
      await request(`templates/${encodeURIComponent(saved.id)}`, "PUT", saved);
      setDraft(undefined);
      if (!market) {
        setQuery("");
        setGroup("我的模板");
      }
      return `已将「${saved.name}」保存到我的模板。`;
    });
  }

  function deploy(template: Template, accountId?: string, sessionName?: string) {
    const target = sessionName ? `将复用实例「${sessionName}」` : "系统会自动复用合适的实例，找不到时会新建实例";
    if (!window.confirm(`${target}。复用时将停止原服务并切换到「${template.name}」，正在处理的请求可能中断。确认部署吗？`)) return;
    return action("deploy", async () => {
      const response = await request("deploy", "POST", { template, accountId, sessionName });
      const started: PluginRun = await response.json();
      setRun(started);
      setDraft(undefined);
      return `已提交「${template.name}」的部署任务。`;
    });
  }

  function favorite(t: Template) {
    return action("favorite", async () => {
      await request(`templates/${encodeURIComponent(t.id)}/favorite`, "PUT", { favorite: !t.favorite });
      return t.favorite ? `已取消收藏「${t.name}」。` : `已收藏「${t.name}」。`;
    });
  }

  function remove(t: Template) {
    if (t.builtin || !window.confirm(`确定删除模板「${t.name}」吗？删除后无法恢复。`)) return;
    return action("delete", async () => {
      await request(`templates/${encodeURIComponent(t.id)}`, "DELETE");
      return `已删除「${t.name}」。`;
    });
  }

  function refresh() {
    return action("refresh", async () => {
      await request("templates/refresh", "POST");
      return "已在线检查精选模板。";
    });
  }

  return (
    <div className="workbench wb-stack">
      {market && <HfSearch onSelect={create} />}
      {!draft && error && <Notice error message={error} close={() => setError("")} />}
      {notice && <div className="wb-wrap wb-feedback">
        <Notice message={notice} close={() => { setNotice(""); setRun(undefined); }} />
        {run && <button className="wb-primary" onClick={() => { location.hash = "#sessions"; }}>
          查看实例{run.sessionName && ` ${run.sessionName}`} <ArrowUpRight size={15} />
        </button>}
      </div>}
      <section className="wb-panel">
        <div className="wb-wrap wb-toolbar">
          {market ? (
            <>
              <h2>精选模型</h2>
              <label className="wb-row wb-filter">
                <Cpu size={15} />
                <select aria-label="按 GPU 推荐" value={gpu} onChange={e => setGpu(e.target.value as typeof gpu)}>
                  <option value="">全部 GPU</option>
                  {accelerators.map(acc => <option key={acc} value={acc}>{acc === "NONE" ? "CPU" : acc} 推荐</option>)}
                </select>
              </label>
              <button className="wb-push" disabled={!!busy} onClick={refresh}>
                <RefreshCw size={15} />{busy === "refresh" ? "检查中…" : "在线检查"}
              </button>
            </>
          ) : (
            <>
              <div className="wb-row wb-tabs" aria-label="模板范围">
                {["全部", "我的模板", "已收藏", "内置"].map(key => (
                  <button key={key} aria-pressed={key === group} onClick={() => setGroup(key)}>{key}</button>
                ))}
              </div>
              <div className="wb-search wb-local-search">
                <Search size={15} />
                <input type="search" aria-label="搜索模板" placeholder="搜索模板" value={query} onChange={e => setQuery(e.target.value)} />
              </div>
            </>
          )}
          <button className="wb-primary" disabled={!!busy} onClick={() => create()}><Plus size={16} />新建模板</button>
        </div>
        {visible.length === 0 && <div className="wb-empty">
          {market && gpu ? `暂无针对 ${gpu === "NONE" ? "CPU" : gpu} 的推荐，可从搜索结果配置模型。` : "没有匹配的模板。"}
        </div>}
        {visible.map(t => {
          const Icon = t.pluginId === "comfyui" ? Image : Boxes;
          const star = t.favorite ? "取消收藏" : "收藏";
          return (
            <article className="wb-entry" key={t.id}>
              <div className="wb-glyph"><Icon size={21} /></div>
              <div className="wb-name">
                <h3>{t.name}</h3>
                {t.description && <p>{t.description}</p>}
                <small>{t.pluginId}{t.repo && ` / ${t.repo}`}{t.gated && " · 需授权"}</small>
              </div>
              <div className="wb-spec">
                <strong><Cpu size={14} /> {t.gpu === "NONE" ? "CPU" : t.gpu}</strong>
                {t.sizeGB > 0 && <small>{t.sizeGB} GB</small>}
              </div>
              <div className="wb-date">
                {!market && <span>{t.builtin ? "内置" : "自建"}</span>}
                {t.released && <small title="发布日期">{t.released}</small>}
              </div>
              <div className="wb-row wb-actions">
                {!t.builtin && <button disabled={!!busy} className="wb-icon wb-danger" title="删除模板" aria-label={`删除 ${t.name}`} onClick={() => remove(t)}><Trash2 size={16} /></button>}
                <button disabled={!!busy} className="wb-icon wb-star" aria-pressed={!!t.favorite} title={star} aria-label={`${star} ${t.name}`} onClick={() => favorite(t)}>
                  <Star size={17} fill={t.favorite ? "currentColor" : "none"} />
                </button>
                <button disabled={!!busy} onClick={() => { setError(""); setDraft(t); }}>{market ? "配置部署" : "编辑与部署"}</button>
              </div>
            </article>
          );
        })}
      </section>
      {draft && <TemplateEditor key={draft.id} template={draft} state={state} busy={busy} error={error}
        close={() => { setDraft(undefined); setError(""); }} save={save} deploy={deploy} reload={reload} />}
    </div>
  );
}
