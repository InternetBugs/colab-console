package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/echohuhu/colab-studio/internal/catalog"
	"github.com/echohuhu/colab-studio/internal/images"
	"github.com/echohuhu/colab-studio/internal/types"
)

func apiError(w http.ResponseWriter, status int, msg string) {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	}
	if status == 401 {
		kind = "authentication_error"
	}
	jsonResponse(w, status, map[string]any{"error": map[string]string{"message": msg, "type": kind}})
}

func (a *StudioApp) gateway() http.Handler {
	panel := a.panelAPI()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(token, "cc-") {
			apiError(w, 401, "请提供 Bearer API Key")
			return
		}
		scope := "chat"
		var target http.Handler = http.HandlerFunc(a.inference)
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/console/"):
			target = panel
			scope = "console:manage"
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				scope = "console:read"
			}
		case r.URL.Path == "/v1/models":
			scope = "models"
		case strings.HasPrefix(r.URL.Path, "/v1/images/"):
			scope = "images"
		}
		if _, err := a.db.Authorize(token, scope); err != nil {
			apiError(w, 401, "密钥无效、过期或权限不足")
			return
		}
		target.ServeHTTP(w, r)
	})
}

func modelName(run types.PluginRun) string {
	for _, v := range []any{run.Inputs["alias"], run.Outputs["model_id"], run.Inputs["model"], run.Inputs["repo"], run.PluginID} {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

type model struct {
	run      types.PluginRun
	template catalog.Template
	port     int
}

func (a *StudioApp) current() (model, error) {
	var active model
	for _, run := range a.Backend.GetStateSnapshot().Runs {
		if run.State != "ready" {
			continue
		}
		if active.run.RunID != "" {
			return model{}, errors.New("存在多个就绪模型，请在实例页保留一个")
		}
		active.run = run
		for _, endpoint := range run.Endpoints {
			if endpoint.Kind == "openai" || run.PluginID == "comfyui" {
				active.port = endpoint.VMPort
				break
			}
		}
		_ = a.db.Get("run", run.RunID, &active.template)
		if active.template.Alias == "" {
			active.template.Alias = modelName(run)
		}
	}
	if active.port <= 0 || active.port > 65535 {
		return model{}, errors.New("模型尚未就绪，请先在控制台手动部署")
	}
	return active, nil
}

// Resolve the transport before submitting any work. Never retry a POST
// on a different transport after it may have reached the model.
func (a *StudioApp) target(m model, realtime bool) (string, *http.Client, error) {
	mode := a.config().Transport
	if realtime || mode != "task" {
		a.tunnels.Lock()
		tunnel, err := a.Backend.OpenLocalTunnel(m.run.SessionName, m.port, 0)
		a.tunnels.Unlock()
		if err == nil && tunnel.Status == "connected" && tunnel.LocalPort > 0 {
			return fmt.Sprintf("http://127.0.0.1:%d", tunnel.LocalPort), nil, nil
		}
		if realtime || mode == "ssh" {
			return "", nil, errors.New("实时连接不可用，请检查实例和 SSH 密钥")
		}
	}
	return fmt.Sprintf("http://127.0.0.1:%d", m.port), a.Backend.TaskClient(m.run.SessionName, m.port), nil
}

func (a *StudioApp) imageTarget(alias string) (images.Target, error) {
	m, err := a.current()
	if err != nil {
		return images.Target{}, err
	}
	t := m.template
	if m.run.PluginID != "comfyui" || alias != "" && alias != t.Alias {
		return images.Target{}, errors.New("请求的图片模型未运行")
	}
	base, client, err := a.target(m, false)
	if err != nil {
		return images.Target{}, err
	}
	return images.Target{URL: base, Client: client, Alias: t.Alias, Session: m.run.SessionName, Workflow: t.Workflow,
		Begin: func() error {
			current, err := a.current()
			if err != nil || current.run.RunID != m.run.RunID {
				return errors.New("排队期间模型已停止或更换")
			}
			return nil
		},
		Complete: func(duration time.Duration, count int) {
			_ = a.db.Usage(m.run.AccountID, m.run.RunID, 0, 0, duration, count)
		},
		EditWorkflow: t.EditWorkflow, Mapping: t.Mapping, EditMapping: t.EditMapping}, nil
}

func (a *StudioApp) exportImage(file string) error {
	m, err := a.current()
	if err != nil {
		return err
	}
	return a.Backend.ExportToDrive(m.run.SessionName, file)
}

func (a *StudioApp) comfy(w http.ResponseWriter, r *http.Request) {
	m, err := a.current()
	if err != nil || m.run.PluginID != "comfyui" {
		http.Error(w, "请先在控制台部署 ComfyUI", 503)
		return
	}
	base, _, err := a.target(m, true)
	if err != nil {
		http.Error(w, err.Error(), 503)
		return
	}
	if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/prompt") {
		a.Backend.SetBusy(m.run.SessionName, true)
		defer a.Backend.SetBusy(m.run.SessionName, false)
	}
	proxy(base, nil, nil).ServeHTTP(w, r)
}

func proxy(base string, client *http.Client, usage *usageMeter) *httputil.ReverseProxy {
	target, _ := url.Parse(base)
	p := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// Only forward headers that the model or WebSocket handshake needs.
			for key := range pr.Out.Header {
				switch http.CanonicalHeaderKey(key) {
				case "Accept", "Accept-Language", "Content-Type", "Content-Encoding", "Range", "If-Range", "If-Modified-Since", "If-None-Match",
					"User-Agent", "Connection", "Upgrade", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions", "Sec-Websocket-Protocol":
				default:
					pr.Out.Header.Del(key)
				}
			}
			if pr.In.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", base)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Access-Control-Allow-Origin")
			if usage != nil && resp.StatusCode == 200 {
				usage.sse = strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
				resp.Body = &meteredBody{ReadCloser: resp.Body, meter: usage}
				resp.Header.Set("X-Accel-Buffering", "no")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				apiError(w, 502, "连接模型失败，请检查实例状态")
			}
		},
	}
	if client != nil {
		p.Transport = client.Transport
	}
	return p
}

func (a *StudioApp) inference(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasPrefix(r.URL.Path, "/v1/images/") {
		a.images.ServeHTTP(w, r)
		return
	}
	m, err := a.current()
	if r.Method == "GET" && r.URL.Path == "/v1/models" {
		data := []map[string]any{}
		if err == nil {
			data = append(data, map[string]any{"id": m.template.Alias, "object": "model", "owned_by": "colab", "created": int64(0)})
		}
		jsonResponse(w, 200, map[string]any{"object": "list", "data": data})
		return
	}
	if r.Method != "POST" || (r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/v1/completions" && r.URL.Path != "/v1/embeddings" && r.URL.Path != "/v1/responses") {
		apiError(w, 404, "接口不存在")
		return
	}
	if err != nil || m.run.PluginID == "comfyui" {
		apiError(w, 503, "当前没有已就绪的语言模型")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
	if err != nil {
		apiError(w, 413, "请求读取失败或超过 64 MiB")
		return
	}
	var input struct {
		Model         string          `json:"model"`
		Stream        bool            `json:"stream"`
		StreamOptions json.RawMessage `json:"stream_options"`
	}
	if json.Unmarshal(body, &input) != nil {
		apiError(w, 400, "请求需要 JSON 格式")
		return
	}
	if input.Model != "" && input.Model != m.template.Alias {
		apiError(w, 404, "请求的模型未运行")
		return
	}
	if input.Model == "" || input.Stream && len(input.StreamOptions) == 0 && r.URL.Path == "/v1/chat/completions" {
		var obj map[string]json.RawMessage
		if json.Unmarshal(body, &obj) != nil || obj == nil {
			apiError(w, 400, "请提交 JSON 对象")
			return
		}
		obj["model"], _ = json.Marshal(m.template.Alias)
		if input.Stream && len(input.StreamOptions) == 0 && r.URL.Path == "/v1/chat/completions" {
			obj["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		}
		body, _ = json.Marshal(obj)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Del("Upgrade")
	r.Header.Del("Connection")
	if err := a.queue.acquire(r.Context()); err != nil {
		apiError(w, 429, err.Error())
		return
	}
	defer a.queue.release()
	active, err := a.current()
	if err != nil || active.run.RunID != m.run.RunID {
		apiError(w, 409, "排队期间模型已停止或更换")
		return
	}
	a.Backend.SetBusy(m.run.SessionName, true)
	defer a.Backend.SetBusy(m.run.SessionName, false)
	base, client, err := a.target(m, false)
	if err != nil {
		apiError(w, 503, err.Error())
		return
	}
	if client != nil && input.Stream {
		if !strings.HasPrefix(r.RequestURI, "/api/inference/") {
			apiError(w, 400, "当前为 CLI 任务模式，请使用 stream=false")
			return
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(body, &obj) != nil {
			apiError(w, 400, "请求需要 JSON 格式")
			return
		}
		obj["stream"] = json.RawMessage(`false`)
		delete(obj, "stream_options")
		body, _ = json.Marshal(obj)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}
	started := time.Now()
	var meter usageMeter
	proxy(base, client, &meter).ServeHTTP(w, r)
	_ = a.db.Usage(m.run.AccountID, m.run.RunID, meter.prompt, meter.generated, time.Since(started), 0)
}

// Collect only counts from the response. Limit in-memory inspection even
// when a streaming server emits a malformed event without a newline.
type usageMeter struct {
	sse, overflow     bool
	buf               []byte
	prompt, generated int64
}
type meteredBody struct {
	io.ReadCloser
	meter *usageMeter
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	m := b.meter
	data := p[:n]
	for len(data) > 0 {
		chunk, rest, done := data, []byte(nil), false
		if m.sse {
			chunk, rest, done = bytes.Cut(data, []byte("\n"))
		}
		if len(m.buf)+len(chunk) > 8<<20 {
			m.overflow = true
		}
		if !m.overflow {
			m.buf = append(m.buf, chunk...)
		}
		if done {
			m.consume()
		}
		data = rest
	}
	if err == io.EOF {
		m.consume()
	}
	return n, err
}

func (m *usageMeter) consume() {
	line := bytes.TrimSpace(bytes.TrimPrefix(m.buf, []byte("data:")))
	m.buf = m.buf[:0]
	if m.overflow {
		m.overflow = false
		return
	}
	type usage struct {
		Prompt     int64 `json:"prompt_tokens"`
		Completion int64 `json:"completion_tokens"`
		Input      int64 `json:"input_tokens"`
		Output     int64 `json:"output_tokens"`
	}
	var event struct {
		Usage    *usage
		Response struct{ Usage *usage }
	}
	if json.Unmarshal(line, &event) != nil {
		return
	}
	u := event.Usage
	if u == nil {
		u = event.Response.Usage
	}
	if u != nil {
		m.prompt = max(u.Prompt, u.Input)
		m.generated = max(u.Completion, u.Output)
	}
}
