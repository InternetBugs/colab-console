import {
  ArrowUp, Bot, CircleStop, History, ImagePlus, MessageSquare, Plus, SlidersHorizontal, Trash2, X,
} from "lucide-react";
import { useEffect, useRef, useState } from "react";
import {
  apiMessage, complete, defaults, options, splitThinking, type Chat, type Message,
} from "../components/chatCompletion";
import { Notice, errorText, request, uniqueId } from "../components/WorkbenchNotice";
import "../workbench.css";

function Settings({ settings, update }: {
  settings: typeof defaults;
  update: (values: Partial<typeof defaults>) => void;
}) {
  return (
    <div className="wb-stack wb-settings">
      <label>系统提示词<textarea rows={4} value={settings.system} placeholder="设定模型的任务、语气或回答规则"
        onChange={e => update({ system: e.target.value })} /></label>
      <label>
        <span className="wb-row">温度 <output className="wb-push">{settings.temperature}</output></span>
        <input type="range" min={0} max={2} step={0.05} value={settings.temperature} onChange={e => update({ temperature: Number(e.target.value) })} />
      </label>
      <label>
        <span className="wb-row">Top P <output className="wb-push">{settings.topP}</output></span>
        <input type="range" min={0.01} max={1} step={0.01} value={settings.topP} onChange={e => update({ topP: Number(e.target.value) })} />
      </label>
      <label>最大输出长度（tokens）<input type="number" min={1} value={settings.maxTokens} onChange={e => update({ maxTokens: e.target.value })} /></label>
      <label className="wb-check"><input type="checkbox" checked={settings.stream} onChange={e => update({ stream: e.target.checked })} />流式输出</label>
      <label>输出格式
        <select value={settings.format} onChange={e => update({ format: e.target.value })}>
          <option value="text">文本</option>
          <option value="json_object">JSON 对象</option>
          <option value="json_schema">结构化输出（JSON Schema）</option>
        </select>
      </label>
      {settings.format === "json_schema" && <label>JSON Schema
        <textarea className="wb-code" rows={6} spellCheck={false} value={settings.schema}
          placeholder={'{"type":"object","properties":{"answer":{"type":"string"}}}'} onChange={e => update({ schema: e.target.value })} />
      </label>}
      <label>工具定义 JSON
        <textarea className="wb-code" rows={5} spellCheck={false} value={settings.tools}
          placeholder={'[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}]'}
          onChange={e => update({ tools: e.target.value })} />
        <small>模型返回调用参数后，可在输入框手动提交工具结果。</small>
      </label>
      <button onClick={() => update(defaults)}>恢复默认参数</button>
    </div>
  );
}

function Turn({ message, pending }: { message: Message; pending: boolean }) {
  const bot = message.role === "assistant";
  const { answer, thought } = bot ? splitThinking(message.content || "") : { answer: message.content, thought: "" };
  const reasoning = [message.reasoning_content, thought].filter(Boolean).join("\n");
  return (
    <article className={`wb-turn wb-${message.role}`}>
      {bot && <div className="wb-glyph"><Bot size={17} /></div>}
      <div className="wb-bubble">
        {message.role === "tool" && <small>工具结果</small>}
        {message.role === "system" && <small>系统提示词</small>}
        {message.imageDataUrl && <img src={message.imageDataUrl} alt="对话附件" />}
        {reasoning && <details>
          <summary>{pending && !answer ? "思考中…" : "思考过程"}</summary>
          <p>{reasoning}</p>
        </details>}
        {answer && <p>{answer}</p>}
        {message.tool_calls?.map(call => <div className="wb-call" key={call.id}>
          <strong>工具调用 · {call.function.name}</strong>
          <pre className="wb-code">{call.function.arguments}</pre>
        </div>)}
        {pending && !answer && !reasoning && !message.tool_calls?.length && <small role="status">等待模型响应…</small>}
        <div className="wb-row">
          {message.stopped && <small>已停止生成</small>}
          {!!message.tokPerS && <small>{message.tokPerS} tokens/s</small>}
        </div>
      </div>
    </article>
  );
}

function emptyChat(): Chat {
  return { id: uniqueId(), title: "", messages: [], updatedAt: "" };
}

function pendingTools(messages: Message[]) {
  const answered = new Set<string>();
  for (let i = messages.length - 1; i >= 0; i--) {
    const message = messages[i];
    if (message.tool_call_id) answered.add(message.tool_call_id);
    if (message.role === "assistant") {
      return message.tool_calls?.filter(call => !answered.has(call.id)) ?? [];
    }
  }
  return [];
}

const chatPath = (id: string) => `chats/${encodeURIComponent(id)}`;

export default function PlaygroundPage({ model }: { model: string }) {
  const [history, setHistory] = useState<Chat[]>([]);
  const [chat, setChat] = useState(emptyChat);
  const [panel, setPanel] = useState<"history" | "settings" | null>(null);
  const [settings, setSettings] = useState(defaults);
  const [text, setText] = useState("");
  const [image, setImage] = useState("");
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [reading, setReading] = useState(false);
  const [generating, setGenerating] = useState(false);
  const [saving, setSaving] = useState(false);
  const [unsaved, setUnsaved] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const fileInput = useRef<HTMLInputElement>(null);
  const log = useRef<HTMLDivElement>(null);
  const following = useRef(true);
  const stream = useRef<AbortController | null>(null);
  const busy = generating || loading || saving || deleting || reading;
  const tools = pendingTools(chat.messages);
  const tool = tools[0];
  const canSend = !busy && !!model && (!!text.trim() || !!image);

  useEffect(() => {
    const controller = new AbortController();
    async function load() {
      try {
        const response = await request("chats", "GET", undefined, controller.signal);
        const chats: Chat[] = await response.json() ?? [];
        if (!controller.signal.aborted) setHistory(chats.sort((a, b) => b.updatedAt.localeCompare(a.updatedAt)));
      } catch (e) {
        if (!controller.signal.aborted) setError(`读取历史记录失败。${errorText(e)}`);
      } finally {
        if (!controller.signal.aborted) setLoading(false);
      }
    }
    void load();
    return () => { controller.abort(); stream.current?.abort(); };
  }, []);

  useEffect(() => {
    const el = log.current;
    if (el && following.current) el.scrollTop = el.scrollHeight;
  }, [chat]);

  function select(next: Chat) {
    following.current = true;
    setChat(next);
    setUnsaved(false);
    setText("");
    setImage("");
    setError("");
    setPanel(null);
  }

  function attach(file?: File) {
    if (!file || busy) return;
    if (!file.type.startsWith("image/")) {
      setError("请选择图片文件。");
      return;
    }
    const reader = new FileReader();
    setReading(true);
    reader.onload = () => { setImage(String(reader.result)); setError(""); };
    reader.onerror = () => setError("图片读取失败，请重新选择。");
    reader.onloadend = () => setReading(false);
    reader.readAsDataURL(file);
  }

  async function persist(next: Chat) {
    setChat(next);
    setHistory(current => [next, ...current.filter(c => c.id !== next.id)]);
    setSaving(true);
    try {
      await request(chatPath(next.id), "PUT", next);
      setUnsaved(false);
    } catch (e) {
      setUnsaved(true);
      setError(`保存对话失败。${errorText(e)}`);
    } finally {
      setSaving(false);
    }
  }

  async function remove(items: Chat[]) {
    if (busy || !items.length) return;
    const label = items.length === 1 ? `「${items[0].title}」` : `全部 ${items.length} 条历史记录`;
    if (!window.confirm(`确认删除${label}吗？删除后无法恢复。`)) return;
    setDeleting(true);
    setError("");
    try {
      for (const item of items) {
        await request(chatPath(item.id), "DELETE");
        setHistory(current => current.filter(c => c.id !== item.id));
        if (chat.id === item.id) {
          setChat(emptyChat());
          setText("");
          setImage("");
          setUnsaved(false);
        }
      }
    } catch (e) {
      setError(`删除失败。${errorText(e)}`);
    } finally {
      setDeleting(false);
    }
  }

  async function send() {
    if (!canSend || stream.current) return;
    let parameters;
    try {
      parameters = options(settings);
    } catch (e) {
      setPanel("settings");
      setError(errorText(e));
      return;
    }
    const question: Message = {
      id: uniqueId(), role: tool ? "tool" : "user", content: text.trim(),
      imageDataUrl: image || undefined, tool_call_id: tool?.id,
    };
    const messages = [...chat.messages, question];
    const next = {
      ...chat, messages, title: chat.title || question.content.slice(0, 36) || "图片对话", updatedAt: new Date().toISOString(),
    };
    setError("");
    setText("");
    setImage("");
    following.current = true;
    if (tools.length > 1) {
      await persist(next);
      return;
    }
    const controller = new AbortController();
    stream.current = controller;
    setGenerating(true);
    let response: Message = { id: uniqueId(), role: "assistant", content: "" };
    function display(partial: Message) {
      response = partial;
      setChat({ ...next, messages: [...messages, partial] });
    }
    display(response);
    try {
      const context = [
        ...(settings.system.trim() ? [{ role: "system", content: settings.system.trim() }] : []),
        ...messages.map(apiMessage),
      ];
      await complete({ model, messages: context, ...parameters }, controller.signal, response, display);
    } catch (e) {
      if (!controller.signal.aborted) setError(errorText(e));
      if (!response.content && !response.reasoning_content) {
        setChat(chat);
        setText(text);
        setImage(image);
        return;
      }
      response = { ...response, stopped: true, tool_calls: undefined };
    } finally {
      stream.current = null;
      setGenerating(false);
    }
    await persist({ ...next, messages: [...messages, response] });
  }

  return (
    <div className="workbench wb-chat">
      <div className="wb-panel wb-room" onKeyDown={e => { if (e.key === "Escape") setPanel(null); }}>
        <header className="wb-wrap wb-chat-head">
          <div className="wb-row wb-model"><Bot size={18} /><strong>{model || "尚未选择模型"}</strong></div>
          <div className="wb-row wb-push">
            <button disabled={busy} onClick={() => select(emptyChat())}><Plus size={15} />新对话</button>
            <button aria-pressed={panel === "history"} onClick={() => setPanel(panel === "history" ? null : "history")}><History size={15} />历史记录</button>
            <button aria-pressed={panel === "settings"} onClick={() => setPanel(panel === "settings" ? null : "settings")}><SlidersHorizontal size={15} />参数</button>
          </div>
        </header>
        {error && <Notice error message={error} close={() => setError("")} />}
        {unsaved && <div className="wb-row wb-retry">
          <small>此对话还有未保存的消息</small>
          <button disabled={busy} onClick={() => { setError(""); void persist(chat); }}>重新保存</button>
        </div>}
        <div className="wb-conversation">
          <div className="wb-main">
            <div className="wb-log" ref={log} role="log" aria-label="对话内容" onScroll={e => {
              const el = e.currentTarget;
              following.current = el.scrollHeight - el.scrollTop - el.clientHeight < 72;
            }}>
              {chat.messages.length ? chat.messages.map((m, index) => (
                <Turn key={m.id ?? index} message={m} pending={generating && index === chat.messages.length - 1} />
              )) : <div className="wb-welcome">
                <MessageSquare size={30} />
                <h3>{model ? "发送消息，测试模型回答" : "请先启动推理服务"}</h3>
                {model ? <small>可附加图片，或在参数里设置输出格式和工具。</small> : <a href="#sessions">查看实例</a>}
              </div>}
            </div>
            <div className="wb-compose">
              {image && <div className="wb-row wb-attachment">
                <img src={image} alt="待发送图片" />
                <button className="wb-icon" onClick={() => setImage("")} aria-label="移除图片"><X size={15} /></button>
              </div>}
              {tool && !generating && <small>等待工具 {tool.function.name} 的结果</small>}
              <textarea aria-label="消息" rows={2} value={text} disabled={generating || !model}
                placeholder={tool && !generating ? "输入工具返回值" : "输入消息…"}
                onChange={e => setText(e.target.value)} onKeyDown={e => {
                  if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing && e.keyCode !== 229) {
                    e.preventDefault();
                    void send();
                  }
                }} />
              <div className="wb-row">
                <input type="file" accept="image/*" hidden ref={fileInput} onChange={e => {
                  attach(e.target.files?.[0]);
                  e.target.value = "";
                }} />
                <button className="wb-icon" aria-label="添加图片" title="添加图片" disabled={busy || !!tool || !model}
                  onClick={() => fileInput.current?.click()}><ImagePlus size={18} /></button>
                <small>{reading ? "读取图片中…" : saving ? "保存中…" : "Enter 发送，Shift + Enter 换行"}</small>
                {generating ? <button className="wb-push wb-danger" onClick={() => stream.current?.abort()}>
                  <CircleStop size={16} />停止生成
                </button> : <button className="wb-push wb-primary" onClick={send} disabled={!canSend}>
                  <ArrowUp size={16} />{tool ? "提交结果" : "发送"}
                </button>}
              </div>
            </div>
          </div>
          {panel && <aside className="wb-aside">
            <div className="wb-row wb-aside-title">
              <h3>{panel === "settings" ? "推理参数" : "历史记录"}</h3>
              <button className="wb-icon wb-push" aria-label="收起侧栏" onClick={() => setPanel(null)}><X size={17} /></button>
            </div>
            {panel === "settings" ? <Settings settings={settings} update={values => setSettings({ ...settings, ...values })} /> : (
              <div className="wb-stack wb-history">
                {history.length === 0 && <p className="wb-empty">{loading ? "正在加载…" : "暂无历史记录"}</p>}
                {history.map(item => <div key={item.id} className="wb-row">
                  <button className="wb-history-item" disabled={busy} aria-pressed={item.id === chat.id} onClick={() => select(item)}>
                    <strong>{item.title}</strong><small>{new Date(item.updatedAt).toLocaleString("zh-CN")}</small>
                  </button>
                  <button className="wb-icon wb-danger" disabled={busy} onClick={() => remove([item])} aria-label={`删除 ${item.title}`}><Trash2 size={15} /></button>
                </div>)}
                {history.length > 0 && <button className="wb-danger" disabled={busy} onClick={() => remove(history)}>
                  <Trash2 size={15} />{deleting ? "正在清理…" : "清空历史记录"}
                </button>}
              </div>
            )}
          </aside>}
        </div>
      </div>
    </div>
  );
}
