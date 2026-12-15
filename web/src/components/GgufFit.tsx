import { useEffect, useState } from "react";
import { api, formatBytes, type HfRepoInspection } from "../api";
import type { Template } from "../console";
import { Notice, errorText } from "./WorkbenchNotice";

interface Props {
  template: Template;
  hasToken: boolean;
  update: (changes: Partial<Template>) => void;
}

export function GgufFit({ template, hasToken, update }: Props) {
  const [inspection, setInspection] = useState<HfRepoInspection>();
  const [error, setError] = useState("");
  const { inputs, gpu, revision } = template;
  const { quant, ctx, kv, mmproj, lazy_mode } = inputs;
  const repo = template.repo.trim();
  const inspect = repo.includes("/") && !inputs.model_url && !inputs.drive_source;

  useEffect(() => {
    setInspection(undefined);
    setError("");
    if (!inspect) return;
    let stale = false;
    const timer = window.setTimeout(async () => {
      try {
        const result = await api.inspectHf({
          repo, revision, lazyMode: String(lazy_mode || "auto"),
          quant: String(quant || "auto"), ctx: Number(ctx || 0),
          kv: String(kv || "auto"), mmproj: String(mmproj || "auto"),
        });
        if (!stale) setInspection(result);
      } catch (e) {
        if (!stale) setError(errorText(e));
      }
    }, 350);
    return () => { stale = true; clearTimeout(timer); };
  }, [inspect, repo, revision, lazy_mode, quant, ctx, kv, mmproj]);

  if (!inspect) return null;
  if (error) return <Notice error message={`量化检查失败。${error}`} />;
  if (!inspection) return <small role="status">正在检查 GGUF 量化文件和显存需求…</small>;
  const { metadata, selectedMmproj, gpuMatrix, variants, warning, source } = inspection;
  return (
    <div className="wb-fit wb-stack">
      <div className="wb-wrap">
        <h3>显存预估</h3>
        <small>{source}</small>
        {metadata?.architecture && <small>{metadata.architecture}</small>}
        {!!metadata?.contextLength && <small>最大上下文 {metadata.contextLength.toLocaleString()}</small>}
        {metadata?.hasMtp && <small>支持 MTP</small>}
        {selectedMmproj && <small>视觉投影 {selectedMmproj}</small>}
      </div>
      {(inspection.gated || template.gated) && <div className="wb-wrap wb-warning">
        {hasToken ? "该仓库需要授权，请确认 HF Token 有访问权限。" : "该仓库需要授权，请在账号页设置 HF Token。"}
        <a href={`https://huggingface.co/${repo}`} target="_blank" rel="noreferrer">申请授权</a>
        <a href="#accounts">管理账号</a>
        {repo.toLowerCase().includes("qwen3.8-27b") && <button type="button" onClick={() => update({
          repo: "JonathanColetti/Qwen3.8-27B-Uncensored-GGUF", gated: false, revision: "main",
          inputs: { ...inputs, filename: "", quant: "auto" }, sizeGB: 0,
        })}>切换公开仓库</button>}
      </div>}
      {warning && <small>{warning}</small>}
      <div className="wb-matrix">
        {gpuMatrix?.map(({ gpuLabel, accelerator, fit, error }) => (
          <button key={gpuLabel} type="button" aria-pressed={accelerator === gpu} disabled={!fit}
            title={fit ? "使用这组 GPU、量化与上下文参数" : error}
            onClick={() => fit && update({ gpu: accelerator, inputs: { ...inputs, filename: fit.files[0], quant: fit.quant, kv: fit.kv, ctx: fit.ctx } })}>
            <strong>{gpuLabel}</strong>
            {fit ? <>
              <span>{fit.quant} / KV {fit.kv}</span>
              <small>上下文 {fit.ctx.toLocaleString()}</small>
              <meter min={0} max={fit.budgetMib} value={fit.estimateMib} aria-label="预计显存占用" />
              <small>{(fit.estimateMib / 1024).toFixed(1)} / {(fit.budgetMib / 1024).toFixed(1)} GiB</small>
            </> : <small>{error || "显存不足"}</small>}
          </button>
        ))}
      </div>
      {!!variants?.length && <div className="wb-wrap wb-variants">
        {variants.map(v => <button key={v.quant} type="button" aria-pressed={v.quant === quant}
          onClick={() => update({ inputs: { ...inputs, filename: v.files[0], quant: v.quant }, sizeGB: v.size / 1e9 })}>{v.quant} <small>{formatBytes(v.size)}</small></button>)}
      </div>}
    </div>
  );
}
