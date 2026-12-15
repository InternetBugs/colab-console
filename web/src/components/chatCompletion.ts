import { request } from "./WorkbenchNotice";

export interface ToolCall {
  id: string;
  type: "function";
  function: { name: string; arguments: string };
}

export interface Message {
  id: string;
  role: "user" | "assistant" | "tool" | "system";
  content: string;
  imageDataUrl?: string;
  reasoning_content?: string;
  tool_calls?: ToolCall[];
  tool_call_id?: string;
  tokPerS?: number;
  stopped?: boolean;
}

export interface Chat {
  id: string;
  title: string;
  messages: Message[];
  updatedAt: string;
}

export const defaults = {
  system: "", temperature: 0.7, topP: 1, maxTokens: "1024", stream: true,
  format: "text", schema: "", tools: "",
};

function parseJson(raw: string, label: string) {
  try {
    return JSON.parse(raw);
  } catch {
    throw new Error(`${label}的 JSON 格式有误。`);
  }
}

export function options(settings: typeof defaults) {
  const max_tokens = Number(settings.maxTokens);
  if (!Number.isSafeInteger(max_tokens) || max_tokens <= 0) throw new Error("最大输出长度需要填写正整数。");
  const tools = settings.tools.trim() ? parseJson(settings.tools, "工具定义") : undefined;
  if (tools !== undefined && (!Array.isArray(tools) || tools.some(t => t?.type !== "function" || !t.function?.name))) {
    throw new Error("工具定义需要 JSON 数组，每项都要填写 type 为 function 和函数名 function.name。");
  }
  let response_format;
  if (settings.format === "json_object") response_format = { type: "json_object" };
  if (settings.format === "json_schema") {
    const value = parseJson(settings.schema, "输出结构");
    if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("请填写 JSON Schema 对象。");
    const json_schema = value.name && value.schema ? value : { name: "result", schema: value };
    response_format = { type: "json_schema", json_schema };
  }
  return {
    max_tokens, temperature: settings.temperature, top_p: settings.topP,
    stream: settings.stream, response_format, tools: tools?.length ? tools : undefined,
  };
}

export function splitThinking(content: string) {
  const parts: string[] = [];
  const answer = content.replace(/<think>([\s\S]*?)(?:<\/think>|$)/g, (_, thought) => {
    parts.push(thought);
    return "";
  });
  return { answer: parts.length ? answer.trimStart() : answer, thought: parts.join("\n") };
}

export function apiMessage(message: Message) {
  const { role, imageDataUrl, content, tool_calls, tool_call_id } = message;
  if (imageDataUrl) {
    return {
      role, content: [
        { type: "text", text: content || "请描述这张图片。" },
        { type: "image_url", image_url: { url: imageDataUrl } },
      ],
    };
  }
  return { role, content: role === "assistant" ? splitThinking(content).answer : content, tool_calls, tool_call_id };
}

interface Delta {
  content?: string;
  reasoning_content?: string;
  reasoning?: string;
  tool_calls?: Array<{ index?: number; id?: string; function?: { name?: string; arguments?: string } }>;
}
interface Chunk {
  error?: { message?: string } | string;
  choices?: Array<{ delta?: Delta; message?: Delta }>;
  timings?: { predicted_per_second?: number };
}

function mergeChunk(message: Message, chunk: Chunk): Message {
  if (chunk.error) throw new Error(typeof chunk.error === "string" ? chunk.error : chunk.error.message || "模型推理失败。");
  const choice = chunk.choices?.[0];
  const delta = choice?.delta ?? choice?.message;
  const next = { ...message };
  if (delta?.content) next.content += delta.content;
  const thought = delta?.reasoning_content || delta?.reasoning;
  if (thought) next.reasoning_content = (message.reasoning_content ?? "") + thought;
  if (chunk.timings?.predicted_per_second) next.tokPerS = Math.round(chunk.timings.predicted_per_second * 10) / 10;
  if (delta?.tool_calls?.length) {
    const calls = [...(message.tool_calls ?? [])];
    delta.tool_calls.forEach((part, i) => {
      const index = part.index ?? i;
      const prev = calls[index];
      calls[index] = {
        id: part.id || prev?.id || `call_${index}`,
        type: "function",
        function: {
          name: (prev?.function.name || "") + (part.function?.name || ""),
          arguments: (prev?.function.arguments || "") + (part.function?.arguments || ""),
        },
      };
    });
    next.tool_calls = calls;
  }
  return next;
}

export async function complete(body: object, signal: AbortSignal, initial: Message, render: (value: Message) => void) {
  const response = await request("inference/v1/chat/completions", "POST", body, signal);
  if (!response.body) throw new Error("模型返回了空响应。");
  let result = initial;
  function consume(chunk: Chunk) {
    result = mergeChunk(result, chunk);
    render(result);
  }
  if (response.headers.get("content-type")?.includes("application/json")) {
    consume(await response.json());
  } else {
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
    let pending = "";
    try {
      read: while (true) {
        const { value, done } = await reader.read();
        pending += value ?? "";
        const lines = pending.split(/\r?\n/);
        pending = done ? "" : lines.pop() ?? "";
        for (const line of lines) {
          if (!line.startsWith("data:")) continue;
          const data = line.slice(5).trim();
          if (data === "[DONE]") break read;
          if (data) consume(parseJson(data, "流式响应"));
        }
        if (done) break;
      }
    } finally {
      await reader.cancel().catch(() => {});
    }
  }
  if (!result.content && !result.reasoning_content && !result.tool_calls?.length) throw new Error("模型没有返回消息，请检查模型和推理参数。");
  return result;
}
