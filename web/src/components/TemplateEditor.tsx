import { FolderPlus, Rocket, Save, X } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { api, pickText, type Accelerator, type AppStateSnapshot, type PluginManifest } from "../api";
import { deploymentName, isDeploying, type Template } from "../console";
import { CancelRunButton } from "../pages/DeploymentsPage";
import { DeploymentProgress } from "./DeploymentProgress";
import { GgufFit } from "./GgufFit";
import { Notice, errorText, uniqueId } from "./WorkbenchNotice";

export const accelerators: Accelerator[] = ["T4", "L4", "A100", "H100", "G4", "NONE", "V5E1", "V6E1"];

interface Props {
  template: Template;
  state: AppStateSnapshot;
  busy: string;
  error: string;
  close: () => void;
  save: (template: Template) => void;
  deploy: (template: Template, accountId?: string, sessionName?: string) => void;
  reload: () => Promise<void>;
}

function defaults(plugin?: PluginManifest) {
  const inputs: Template["inputs"] = {};
  for (const field of plugin?.inputs ?? []) {
    if (field.default !== undefined) inputs[field.id] = field.default;
  }
  return inputs;
}

function repoField(plugin?: PluginManifest) {
  return plugin?.inputs?.find(field => field.type === "hf-model" || field.id === "repo" || field.id === "model");
}

export function newTemplate(plugin: PluginManifest, gpu: Accelerator, repo?: string): Template {
  const inputs = defaults(plugin);
  const source = repoField(plugin);
  return {
    id: uniqueId(), name: repo?.split("/").pop() ?? "", alias: "", description: "", gpu,
    sizeGB: 0, released: "", gated: false, repo: repo ?? String(inputs[source?.id ?? "repo"] ?? ""),
    revision: "main", pluginId: plugin.id, inputs,
  };
}

function jsonText(value: unknown) {
  return value ? JSON.stringify(value, null, 2) : "";
}

function jsonObject(text: string, title: string): Record<string, unknown> | undefined {
  if (!text.trim()) return;
  let value: unknown;
  try {
    value = JSON.parse(text);
  } catch {
    throw new Error(`${title}的 JSON 格式有误，请检查引号、括号和逗号。`);
  }
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error(`${title}需要 JSON 对象。`);
  return value as Record<string, unknown>;
}

function parseWorkflow(raw: string, pairs: string, label: string) {
  const workflow = jsonObject(raw, `${label}工作流`);
  const mapping = jsonObject(pairs, `${label}参数映射`);
  if (workflow && (Array.isArray(workflow.nodes) || !Object.keys(workflow).length)) {
    throw new Error(`请使用 ComfyUI 导出的 API 格式${label}工作流。`);
  }
  for (const [key, path] of Object.entries(mapping ?? {})) {
    if (!key.trim() || typeof path !== "string" || !/^[^.\s]+\.[^.\s]+$/.test(path)) {
      throw new Error(`${label}参数「${key}」需要 nodeId.inputName 格式，例如 6.text。`);
    }
    const [nodeId] = path.split(".");
    if (!workflow || !Object.hasOwn(workflow, nodeId)) throw new Error(`${label}工作流中找不到节点 ${nodeId}。`);
  }
  return { workflow, mapping: mapping as Template["mapping"] };
}

function PluginField({ field, value, onChange }: {
  field: PluginManifest["inputs"][number];
  value: string | number | boolean | undefined;
  onChange: (value: string | number | boolean) => void;
}) {
  const title = pickText(field.label, "zh-CN") || field.id;
  const multiline = field.id.endsWith("_json") || field.id === "extra_args";
  const options = field.options ?? [];
  const text = String(value ?? "");
  if (field.type === "bool") {
    return <label className="wb-check">
      <input type="checkbox" checked={value === true || value === "true"} onChange={e => onChange(e.target.checked)} />
      {title}{field.help && <small>{pickText(field.help, "zh-CN")}</small>}
    </label>;
  }
  return (
    <label className={multiline || field.id.endsWith("_url") ? "wb-wide" : ""}>
      <span>{title}{field.required && " *"}</span>
      {field.type === "select" ? (
        <select value={text} required={field.required} onChange={e => onChange(e.target.value)}>
          {!options.includes(text) && <option value={text}>{text || "请选择"}</option>}
          {options.map(option => <option key={option} value={option}>{option}</option>)}
        </select>
      ) : multiline ? (
        <textarea rows={2} value={text} required={field.required} onChange={e => onChange(e.target.value)} />
      ) : (
        <input type={field.type === "number" ? "number" : field.type === "secret" ? "password" : "text"}
          min={field.min} max={field.max} required={field.required} value={text} autoComplete="off"
          onChange={e => onChange(field.type === "number" && e.target.value !== "" ? e.target.valueAsNumber : e.target.value)} />
      )}
      {field.help && <small>{pickText(field.help, "zh-CN")}</small>}
      {field.type === "secret" && <small>密钥仅用于本次部署。</small>}
    </label>
  );
}

export function TemplateEditor({ template, state, busy, error, close, save, deploy, reload }: Props) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [draft, setDraft] = useState(() => {
    const plugin = state.plugins.find(p => p.id === template.pluginId);
    const inputs = { ...defaults(plugin), ...template.inputs };
    const source = repoField(plugin);
    return {
      ...template, inputs, repo: template.repo || String(inputs[source?.id ?? "repo"] ?? ""),
      alias: template.alias || String(inputs.alias ?? ""), revision: template.revision || String(inputs.revision ?? "main"),
    };
  });
  const [accountId, setAccountId] = useState("");
  const [sessionName, setSessionName] = useState("");
  const [validation, setValidation] = useState("");
  const [importPath, setImportPath] = useState("");
  const [importing, setImporting] = useState(false);
  const [workflows, setWorkflows] = useState({
    workflow: jsonText(template.workflow) || String(template.inputs.workflow_json || ""), mapping: jsonText(template.mapping),
    editWorkflow: jsonText(template.editWorkflow) || String(template.inputs.edit_workflow_json || ""), editMapping: jsonText(template.editMapping),
  });
  const plugin = state.plugins.find(p => p.id === draft.pluginId);
  const source = repoField(plugin);
  const inputs = draft.inputs;
  const account = state.accounts.find(a => a.id === (accountId || state.activeAccountId));
  const sessions = state.sessions.filter(s => !s.isOrphan && (!accountId || s.accountId === accountId));
  const session = sessions.find(s => s.name === sessionName);
  const deploying = state.runs.find(isDeploying);
  const locked = !!busy || importing;
  const showWorkflow = plugin?.id === "comfyui" || !!draft.workflow || !!draft.editWorkflow;
  const handled = new Set([source?.id, "alias", "revision", "drive_cache", "drive_source", "model_url"]);
  if (showWorkflow) {
    handled.add("workflow_json");
    handled.add("edit_workflow_json");
  }
  if (plugin?.id === "llama-cpp" || plugin?.id === "vllm") handled.add("api_key");
  const directSource = Boolean(String(inputs.model_url || inputs.drive_source || "").trim());

  useEffect(() => {
    const element = dialog.current!;
    element.showModal();
    return () => element.close();
  }, []);

  function update(changes: Partial<Template>) {
    setDraft(prev => ({ ...prev, ...changes }));
    setValidation("");
  }

  function changeInput(key: string, value: string | number | boolean) {
    if (key === "quant" && plugin?.id === "llama-cpp") {
      update({ inputs: { ...inputs, quant: value, filename: "" }, sizeGB: 0 });
      return;
    }
    update({ inputs: { ...inputs, [key]: value } });
  }

  function switchPlugin(next: PluginManifest) {
    const fresh = newTemplate(next, next.provision.accelerator);
    setSessionName("");
    setWorkflows({ workflow: "", mapping: "", editWorkflow: "", editMapping: "" });
    update({
      pluginId: next.id, inputs: fresh.inputs, gpu: fresh.gpu, repo: fresh.repo,
      revision: fresh.revision, gated: false, sizeGB: 0, workflow: undefined, editWorkflow: undefined,
      mapping: undefined, editMapping: undefined,
    });
  }

  async function importPlugin() {
    setImporting(true);
    setValidation("");
    try {
      const manifest = await api.importPlugin(importPath.trim());
      await reload();
      switchPlugin(manifest);
      setImportPath("");
    } catch (e) {
      setValidation(errorText(e));
    } finally {
      setImporting(false);
    }
  }

  function submit(isDeploy: boolean) {
    if (locked || !plugin || (isDeploy && deploying)) return;
    try {
      if (!draft.name.trim()) throw new Error("请填写模板名称。");
      const values = { ...inputs };
      if (handled.has("api_key")) delete values.api_key;
      const drive = String(values.drive_source ?? "").trim();
      if (/^(?:[/\\]|[a-z]:)|(?:^|[/\\])\.\.(?:[/\\]|$)/i.test(drive)) {
        throw new Error("请使用 Drive 中的相对路径，例如 models/model.gguf。");
      }
      if (source) values[source.id] = draft.repo.trim();
      if (values.drive_source !== undefined) values.drive_source = drive;
      if (values.model_url !== undefined) values.model_url = String(values.model_url).trim();
      values.drive_cache = !!values.drive_cache;
      const revision = draft.revision.trim() || "main";
      const alias = draft.alias.trim() || draft.repo.trim().split("/").pop() || draft.id;
      for (const field of plugin.inputs ?? []) {
        if (field.id === "alias") values.alias = alias;
        if (field.id === "revision") values.revision = revision;
        if (field.type === "secret" && !isDeploy) delete values[field.id];
        if (field.type === "number" && values[field.id] === "") delete values[field.id];
      }
      const result: Template = {
        ...draft, name: draft.name.trim(), alias, revision, inputs: values, repo: draft.repo.trim(),
      };
      if (showWorkflow) {
        delete values.workflow_json;
        delete values.edit_workflow_json;
        const generate = parseWorkflow(workflows.workflow, workflows.mapping, "生成");
        const edit = parseWorkflow(workflows.editWorkflow, workflows.editMapping, "编辑");
        result.workflow = generate.workflow;
        result.mapping = generate.mapping;
        result.editWorkflow = edit.workflow;
        result.editMapping = edit.mapping;
      }
      if (isDeploy) {
        if (sessionName && !session) throw new Error("目标实例已失效，请重新选择。");
        deploy(result, session?.accountId || accountId || undefined, sessionName || undefined);
      } else {
        save(result);
      }
    } catch (e) {
      setValidation(errorText(e));
    }
  }

  return (
    <dialog ref={dialog} className="wb-editor" aria-labelledby="wb-editor-title"
      onCancel={e => { e.preventDefault(); if (!locked) close(); }}>
      <form onSubmit={e => {
        e.preventDefault();
        submit((e.nativeEvent as SubmitEvent).submitter?.getAttribute("value") === "deploy");
      }}>
        <header className="wb-wrap">
          <h2 id="wb-editor-title">{template.name || "新建模板"}</h2>
          <button className="wb-icon wb-push" type="button" aria-label="关闭配置" onClick={close} disabled={locked}><X size={19} /></button>
        </header>
        <div inert={locked} className="wb-editor-body">
          <div className="wb-grid">
            <label>模板名称 *<input required value={draft.name} onChange={e => update({ name: e.target.value })} /></label>
            <label>API 模型别名<input value={draft.alias} placeholder="自动生成" onChange={e => update({ alias: e.target.value })} /></label>
            <label className="wb-wide">说明<input value={draft.description} onChange={e => update({ description: e.target.value })} /></label>
            <label>部署插件
              <select value={draft.pluginId} onChange={e => switchPlugin(state.plugins.find(p => p.id === e.target.value)!)}>
                {!plugin && <option disabled value={draft.pluginId}>{draft.pluginId}（未安装）</option>}
                {state.plugins.map(p => <option key={p.id} value={p.id}>{pickText(p.name, "zh-CN") || p.id}</option>)}
              </select>
            </label>
            <label>目标 GPU
              <select value={draft.gpu} disabled={!!session} onChange={e => update({ gpu: e.target.value as Accelerator })}>
                {accelerators.map(acc => {
                  const specs = account?.eligibleSpecs?.filter(s => s.accelerator === acc);
                  const hint = specs?.length ? (specs.some(s => s.eligible) ? "（可申请）" : "（无权限）") : "";
                  return <option key={acc} value={acc}>{acc === "NONE" ? "CPU" : acc}{hint}</option>;
                })}
              </select>
            </label>
            <details className="wb-wide">
              <summary>导入本地插件</summary>
              <div className="wb-row">
                <input aria-label="插件目录" value={importPath} onChange={e => setImportPath(e.target.value)} placeholder="包含 plugin.toml 和 worker.py 的目录" />
                <button type="button" disabled={!importPath.trim()} onClick={importPlugin}><FolderPlus size={15} />导入</button>
              </div>
            </details>
          </div>
          <section className="wb-stack">
            <h3>模型来源</h3>
            <div className="wb-grid">
              <label>{source ? pickText(source.label, "zh-CN") : "Hugging Face 仓库"}
                <input value={draft.repo} required={source?.required && !directSource} placeholder="作者 / 仓库名"
                  onChange={e => update({ repo: e.target.value, gated: false, sizeGB: 0, revision: "main",
                    inputs: plugin?.id === "llama-cpp" ? { ...inputs, filename: "", quant: "auto" } : inputs })} />
              </label>
              <label>分支或版本（revision）<input value={draft.revision} placeholder="main" onChange={e => update({ revision: e.target.value })} /></label>
              <label>模型直链<input type="url" value={String(inputs.model_url ?? "")} placeholder="https://…" onChange={e => changeInput("model_url", e.target.value)} /></label>
              <label>Drive 相对路径<input value={String(inputs.drive_source ?? "")} placeholder="models/model.gguf" onChange={e => changeInput("drive_source", e.target.value)} /></label>
              <label className="wb-check"><input type="checkbox" checked={!!inputs.drive_cache} onChange={e => changeInput("drive_cache", e.target.checked)} />缓存模型到 Google Drive</label>
              <label className="wb-check"><input type="checkbox" checked={!!draft.fallbackDownload} onChange={e => update({ fallbackDownload: e.target.checked })} />挂载失败时允许直接下载</label>
            </div>
            {plugin?.id === "llama-cpp" && <GgufFit template={draft} hasToken={state.hasHfToken} update={update} />}
          </section>
          {plugin && <section className="wb-stack">
            <h3>插件参数</h3>
            <div className="wb-grid">
              {plugin.inputs?.filter(f => !handled.has(f.id)).map(field => (
                <PluginField key={field.id} field={field} value={inputs[field.id]} onChange={value => changeInput(field.id, value)} />
              ))}
            </div>
          </section>}
          {showWorkflow && <section className="wb-stack">
            <h3>ComfyUI 工作流</h3>
            <small>粘贴 API 格式的 JSON。参数映射的值填写 nodeId.inputName，例如 6.text。</small>
            {(["workflow", "editWorkflow"] as const).map(key => {
              const mapping = key === "workflow" ? "mapping" : "editMapping";
              const title = key === "workflow" ? "生成" : "编辑";
              return <div className="wb-grid" key={key}>
                <label>{title}工作流 JSON<textarea className="wb-code" rows={5} spellCheck={false} value={workflows[key]}
                  onChange={e => setWorkflows({ ...workflows, [key]: e.target.value })} /></label>
                <label>{title}参数映射 JSON<textarea className="wb-code" rows={5} spellCheck={false} value={workflows[mapping]}
                  placeholder={'{"prompt":"6.text"}'} onChange={e => setWorkflows({ ...workflows, [mapping]: e.target.value })} /></label>
              </div>;
            })}
          </section>}
          <section className="wb-grid">
            <label>部署账号<select value={accountId} onChange={e => { setAccountId(e.target.value); setSessionName(""); }}>
              <option value="">自动选择账号</option>
              {state.accounts.map(a => <option key={a.id} value={a.id}>{a.label || a.email}</option>)}
            </select></label>
            <label>实例<select value={sessionName} onChange={e => {
              setSessionName(e.target.value);
              const target = sessions.find(s => s.name === e.target.value);
              if (target) update({ gpu: target.accelerator });
            }}>
              <option value="">自动复用或新建</option>
              {sessions.map(s => <option key={s.name} value={s.name}>{s.name} / {s.gpuName || s.accelerator}</option>)}
            </select></label>
          </section>
        </div>
        <footer className="wb-stack">
          {(validation || error) && <Notice error message={validation || error} />}
          {deploying ? (
            <div className="wb-wrap">
              <DeploymentProgress run={deploying} title={deploymentName(deploying)} />
              <a href="#deployments">查看任务</a>
              <CancelRunButton key={deploying.runId} run={deploying} />
            </div>
          ) : busy === "deploy" && (
            <progress className="cc-progress" aria-label="正在提交部署请求" />
          )}
          <div className="wb-wrap">
            <button type="submit" value="save" className="wb-push" disabled={locked || !plugin}><Save size={15} />
              {busy === "save" ? "保存中…" : template.builtin ? "另存为新模板" : "保存模板"}
            </button>
            <button type="submit" value="deploy" className="wb-primary" disabled={locked || !plugin || !!deploying}><Rocket size={15} />
              {busy === "deploy" ? "提交中…" : "开始部署"}
            </button>
          </div>
        </footer>
      </form>
    </dialog>
  );
}
