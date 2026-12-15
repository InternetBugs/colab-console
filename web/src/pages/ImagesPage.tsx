import {
  ArrowLeftRight, ChevronDown, ChevronLeft, ChevronRight, CircleAlert, Clock3,
  CloudUpload, Dices, Download, ImagePlus, Images, LoaderCircle, RefreshCw,
  RotateCcw, SlidersHorizontal, Square, WandSparkles, X,
} from "lucide-react";
import { useEffect, useRef, useState, type FormEvent } from "react";
import "../images.css";

const jobsPath = "/api/inference/v1/images/jobs";
const pageSize = 24;
const presets = [
  [1, 1, 1024, 1024], [4, 3, 1024, 768], [3, 4, 768, 1024],
  [16, 9, 1280, 720], [9, 16, 720, 1280],
];

const defaults = {
  model: "", prompt: "", negative_prompt: "", width: 1024, height: 1024,
  n: 1, steps: 20, cfg: 7, seed: -1, lora_name: "", lora_strength: 1,
};
type Params = typeof defaults;
type Job = {
  id: string;
  params: Params;
  edit: boolean;
  status: "queued" | "running" | "canceling" | "canceled" | "failed" | "succeeded";
  stage?: string;
  completed: number;
  created: number;
  files?: string[];
  error?: string;
};
type History = { data: Job[]; total: number };

const labels = {
  queued: "排队中", running: "生成中", canceling: "正在取消",
  canceled: "已取消", failed: "生成失败", succeeded: "已完成",
};
const stages: Record<string, string> = {
  preparing: "准备工作流", uploading: "上传参考图", generating: "生成图片", saving: "保存图片",
};

function active(job: Job) {
  return ["queued", "running", "canceling"].includes(job.status);
}

function fileURL(job: Job, index = 0) {
  return `${jobsPath}/${job.id}/files/${index}`;
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(jobsPath + path, init);
  const result = await response.json().catch(() => null);
  if (!response.ok || !result) {
    throw new Error(result?.error?.message || result?.error || `图片服务请求失败（HTTP ${response.status}）`);
  }
  return result;
}

function message(error: unknown) {
  return error instanceof Error ? error.message : String(error);
}

function JobStatus({ job }: { job: Job }) {
  const running = job.status === "running";
  const text = running ? stages[job.stage || ""] || labels.running : labels[job.status];
  return (
    <div className="im-status" role="status">
      {job.status === "queued" ? <Clock3 /> : active(job) ? <LoaderCircle className="im-loading" /> : <CircleAlert />}
      <strong>{text}</strong>
      {job.error && <span>{job.error}</span>}
      {running && (
        <>
          <progress max={job.params.n} value={job.params.n > 1 ? job.completed : undefined} aria-label={text} />
          <span>已完成 {job.completed} / {job.params.n} 张</span>
        </>
      )}
    </div>
  );
}

export default function ImagesPage({ model }: { model: string }) {
  const [params, setParams] = useState({ ...defaults, model });
  const [edit, setEdit] = useState(false);
  const [reference, setReference] = useState<File | null>(null);
  const [preview, setPreview] = useState("");
  const [history, setHistory] = useState<History>({ data: [], total: 0 });
  const [page, setPage] = useState(0);
  const [refresh, setRefresh] = useState(0);
  const [selected, setSelected] = useState("");
  const [index, setIndex] = useState(0);
  const [submitting, setSubmitting] = useState(false);
  const [exporting, setExporting] = useState(false);
  const [error, setError] = useState("");
  const [loadError, setLoadError] = useState("");
  const [notice, setNotice] = useState("");
  const form = useRef<HTMLFormElement>(null);
  const viewer = useRef<HTMLElement>(null);
  const filePicker = useRef<HTMLInputElement>(null);

  const current = history.data.find((item) => item.id === selected) || history.data[0];
  const files = current?.files || [];
  const fileIndex = Math.min(index, Math.max(0, files.length - 1));
  const pages = Math.max(1, Math.ceil(history.total / pageSize));
  const ratio = params.width > 0 && params.height > 0 ? params.width / params.height : 1;
  const seed = current?.params.seed ?? 0;
  const imageSeed = seed > Number.MAX_SAFE_INTEGER - fileIndex
    ? seed - Number.MAX_SAFE_INTEGER + fileIndex - 1
    : seed + fileIndex;

  useEffect(() => {
    setParams((previous) => ({ ...previous, model }));
  }, [model]);

  useEffect(() => {
    if (!reference) {
      setPreview("");
      return;
    }
    const url = URL.createObjectURL(reference);
    setPreview(url);
    return () => URL.revokeObjectURL(url);
  }, [reference]);

  useEffect(() => {
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    async function load() {
      let delay = 12000;
      try {
        const result = await request<History>(`?limit=${pageSize}&offset=${page * pageSize}`, { signal: controller.signal });
        if (controller.signal.aborted) return;
        if (page && !result.data.length) {
          setPage(page - 1);
          return;
        }
        setHistory(result);
        setLoadError("");
        if (result.data.some(active)) delay = 1500;
      } catch (err) {
        if (!controller.signal.aborted) setLoadError(message(err));
      } finally {
        if (!controller.signal.aborted) timer = setTimeout(load, delay);
      }
    }
    void load();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [page, refresh]);

  function select(id: string) {
    setSelected(id);
    setIndex(0);
    setNotice("");
  }

  function pick(file?: File) {
    if (!file) return;
    if (!["image/jpeg", "image/png"].includes(file.type) || file.size > 16 * 1024 * 1024) {
      setError("请上传 16 MiB 以内的 PNG 或 JPEG 图片。");
      return;
    }
    setError("");
    setReference(file);
  }

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (submitting) return;
    setSubmitting(true);
    setError("");
    try {
      const body = new FormData();
      for (const [name, value] of Object.entries(params)) body.set(name, String(value));
      if (edit && reference) body.set("image", reference);
      const job = await request<Job>("", { method: "POST", body });
      setHistory((previous) => ({
        data: [job, ...previous.data.filter((item) => item.id !== job.id)].slice(0, pageSize),
        total: previous.total + 1,
      }));
      select(job.id);
      setPage(0);
      setRefresh((value) => value + 1);
      viewer.current?.scrollIntoView({ block: "nearest" });
    } catch (err) {
      setError(message(err));
    } finally {
      setSubmitting(false);
    }
  }

  async function act(job: Job, action: "cancel" | "export") {
    setNotice("");
    if (action === "export") setExporting(true);
    try {
      if (action === "cancel") {
        await request(`/${job.id}/cancel`, { method: "POST" });
        setRefresh((value) => value + 1);
      } else {
        await request(`/${job.id}/export?index=${fileIndex}`, { method: "POST" });
        setNotice("已导出到 Drive");
      }
    } catch (err) {
      setNotice(message(err));
    } finally {
      setExporting(false);
    }
  }

  function reuse(job: Job) {
    setParams(job.params);
    setEdit(job.edit);
    setReference(null);
    setError(job.edit ? "参数已填入，请重新选择参考图。" : "");
    form.current?.scrollIntoView({ block: "nearest" });
    form.current?.querySelector("textarea")?.focus({ preventScroll: true });
  }

  function numberField(key: "width" | "height" | "steps" | "cfg" | "lora_strength", title: string, min: number, max: number, step = 1) {
    return (
      <label>{title}
        <input type="number" required min={min} max={max} step={step} value={Number.isNaN(params[key]) ? "" : params[key]}
          onChange={(event) => setParams({ ...params, [key]: event.target.valueAsNumber })} />
      </label>
    );
  }

  return (
    <div className="im-workbench">
      <form className="im-controls" ref={form} onSubmit={submit}>
        <div className="im-switch">
          {["文生图", "图生图"].map((title, i) => (
            <button key={title} type="button" aria-pressed={edit === Boolean(i)}
              onClick={() => { setEdit(Boolean(i)); setError(""); }}>{title}</button>
          ))}
        </div>
        <label>模型别名
          <input value={params.model} placeholder="使用默认模型" maxLength={512}
            onChange={(event) => setParams({ ...params, model: event.target.value })} />
        </label>
        {edit && (
          <div className="im-reference" onDragOver={(event) => event.preventDefault()}
            onDrop={(event) => { event.preventDefault(); pick(event.dataTransfer.files[0]); }}>
            <input hidden type="file" ref={filePicker} accept="image/png,image/jpeg"
              onChange={(event) => { pick(event.target.files?.[0]); event.target.value = ""; }} />
            <button type="button" onClick={() => filePicker.current?.click()}>
              {preview ? <img src={preview} alt="参考图" /> : <ImagePlus />}
              <span>{reference?.name || "点击或拖入参考图"}<small>{reference ? "点击更换" : "PNG、JPEG，最大 16 MiB"}</small></span>
            </button>
            {reference && <button type="button" aria-label="移除参考图" onClick={() => setReference(null)}><X /></button>}
          </div>
        )}
        <label>提示词
          <textarea rows={4} required value={params.prompt} placeholder={edit ? "描述想要保留和修改的部分" : "描述画面主体、环境、光线和风格"}
            onChange={(event) => setParams({ ...params, prompt: event.target.value })} />
        </label>
        <label>反向提示词
          <textarea rows={2} value={params.negative_prompt} placeholder="不希望出现的内容（可选）"
            onChange={(event) => setParams({ ...params, negative_prompt: event.target.value })} />
        </label>
        <div className="im-presets" aria-label="画幅比例" role="group">
          {presets.map(([x, y, width, height]) => (
            <button type="button" key={x} aria-pressed={params.width * y === params.height * x}
              onClick={() => setParams({ ...params, width, height })}>
              <i style={{ width: 18 * x / Math.max(x, y), height: 18 * y / Math.max(x, y) }} />{x}:{y}
            </button>
          ))}
        </div>
        <div className="im-dimensions">
          {numberField("width", "宽度", 64, 4096)}
          <button type="button" aria-label="交换宽高"
            onClick={() => setParams({ ...params, width: params.height, height: params.width })}><ArrowLeftRight /></button>
          {numberField("height", "高度", 64, 4096)}
          <label>张数
            <select value={params.n} onChange={(event) => setParams({ ...params, n: Number(event.target.value) })}>
              {Array.from({ length: 10 }, (_, i) => <option key={i}>{i + 1}</option>)}
            </select>
          </label>
        </div>
        <details>
          <summary><SlidersHorizontal />采样参数与 LoRA<ChevronDown /></summary>
          <div className="im-advanced">
            <div className="im-pair">
              {numberField("steps", "采样步数", 1, 150)}
              {numberField("cfg", "提示词强度 CFG", 0, 100, 0.1)}
            </div>
            <label>种子
              <span className="im-seed">
                <input type="number" min={0} max={Number.MAX_SAFE_INTEGER} placeholder="每次随机"
                  value={params.seed < 0 ? "" : params.seed}
                  onChange={(event) => setParams({ ...params, seed: event.target.value ? event.target.valueAsNumber : -1 })} />
                <button type="button" aria-label="使用随机种子" title="使用随机种子" onClick={() => setParams({ ...params, seed: -1 })}><Dices /></button>
              </span>
            </label>
            <div className="im-pair im-lora">
              <label>LoRA 文件名
                <input value={params.lora_name} placeholder="如 film.safetensors"
                  onChange={(event) => setParams({ ...params, lora_name: event.target.value })} />
              </label>
              {numberField("lora_strength", "权重", -10, 10, 0.05)}
            </div>
          </div>
        </details>
        {error && <p className="im-error" role="alert">{error}</p>}
        <button className="im-submit" type="submit" disabled={submitting || !params.prompt.trim() || (edit && !reference)}>
          {submitting ? <LoaderCircle className="im-loading" /> : <WandSparkles />}
          {submitting ? "正在提交" : `生成 ${params.n} 张图片`}
        </button>
      </form>

      <div className="im-output">
        <section className="im-viewer" ref={viewer} aria-label="图片预览">
          <div className="im-bar">
            <h3>{current ? labels[current.status] : "画布预览"}</h3>
            {current && <span className="im-model">{current.params.model}</span>}
            {current && active(current) && (
              <button disabled={current.status === "canceling"} onClick={() => void act(current, "cancel")}><Square />取消任务</button>
            )}
            {files.length > 1 && (
              <div className="im-nav">
                <button aria-label="上一张" disabled={fileIndex === 0} onClick={() => setIndex(fileIndex - 1)}><ChevronLeft /></button>
                {fileIndex + 1} / {files.length}
                <button aria-label="下一张" disabled={fileIndex + 1 === files.length} onClick={() => setIndex(fileIndex + 1)}><ChevronRight /></button>
              </div>
            )}
          </div>
          <div className="im-canvas">
            {current ? (
              files.length ? (
                <img key={files[fileIndex]} src={fileURL(current, fileIndex)} alt={current.params.prompt}
                  onError={() => setNotice("图片无法读取，请刷新历史记录。")} />
              ) : <JobStatus job={current} />
            ) : (
              <div className="im-frame" style={{ aspectRatio: ratio, width: `min(80cqw, ${78 * ratio}cqh)` }}>
                <Images /><span>{params.width || "—"} × {params.height || "—"}</span>
              </div>
            )}
          </div>
          {current && (
            <div className="im-caption">
              <p>{current.params.prompt}</p>
              <small>{current.params.width} × {current.params.height}　{current.params.steps} 步　种子 {imageSeed}</small>
              <div className="im-actions">
                <button onClick={() => reuse(current)}><RotateCcw />复用参数</button>
                {files.length > 0 && (
                  <>
                    <a download href={`${fileURL(current, fileIndex)}?download=1`}><Download />下载</a>
                    <button disabled={exporting} onClick={() => void act(current, "export")}>
                      {exporting ? <LoaderCircle className="im-loading" /> : <CloudUpload />}导出到 Drive
                    </button>
                  </>
                )}
              </div>
              {current.error && files.length > 0 && <p className="im-error">{current.error}</p>}
              {notice && <p role="status">{notice}</p>}
            </div>
          )}
        </section>
        <section className="im-history" aria-label="历史图库">
          <div className="im-bar">
            <h3>历史图库</h3>
            <span>{history.total} 个任务</span>
            <div className="im-nav">
              {pages > 1 && (
                <>
                  <button aria-label="上一页" disabled={page === 0} onClick={() => { select(""); setPage(page - 1); }}><ChevronLeft /></button>
                  {page + 1} / {pages}
                  <button aria-label="下一页" disabled={page + 1 >= pages} onClick={() => { select(""); setPage(page + 1); }}><ChevronRight /></button>
                </>
              )}
              <button aria-label="刷新图库" onClick={() => setRefresh((v) => v + 1)}><RefreshCw /></button>
            </div>
          </div>
          {loadError && <p className="im-error" role="alert">{loadError}</p>}
          {!history.total && !loadError && <p className="im-empty">生成后，在这里查看图片或复用参数。</p>}
          <div className="im-gallery">
            {history.data.map((item) => (
              <button key={item.id} aria-pressed={item.id === current?.id}
                title={`${new Date(item.created * 1000).toLocaleString()}  ${item.params.prompt}`}
                onClick={() => { select(item.id); viewer.current?.scrollIntoView({ block: "nearest" }); }}>
                <span className="im-thumb">
                  {item.files?.length ? (
                    <><img src={fileURL(item)} loading="lazy" alt={item.params.prompt} />{item.files.length > 1 && <b>{item.files.length} 张</b>}</>
                  ) : (
                    <>{active(item) ? <Clock3 /> : <CircleAlert />}{labels[item.status]}</>
                  )}
                </span>
                <span>{item.params.prompt}</span>
              </button>
            ))}
          </div>
        </section>
      </div>
    </div>
  );
}
