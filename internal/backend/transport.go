package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/echohuhu/colab-studio/internal/cli"
)

// Bind operations to the selected account and the existing runtime. A session
// name alone can refer to different VMs after switching accounts or restarting.
type cliSession struct {
	name, account, endpoint string
	options                 cli.RunColabOptions
}

func (b *RealBackend) cliSession(name string) (cliSession, error) {
	var target cliSession
	b.mu.RLock()
	if b.activeAccountID != nil && b.pendingAdd == nil {
		for _, s := range b.sessions {
			if s.Name == name && !s.IsOrphan && s.AccountID == *b.activeAccountID {
				target.name, target.account, target.endpoint = name, s.AccountID, s.Endpoint
				target.options.OAuthClientPath = b.settings.OAuthClientPath
				break
			}
		}
	}
	b.mu.RUnlock()
	if target.name == "" || target.endpoint == "" {
		return cliSession{}, errors.New("请切换到会话所属账号，并选择该账号下的活动会话")
	}
	target.options.ConfigPath = b.sessionConfigFor(target.account)
	var entries map[string]struct{ Endpoint string }
	raw, err := os.ReadFile(target.options.ConfigPath)
	if err != nil || json.Unmarshal(raw, &entries) != nil || entries[name].Endpoint != target.endpoint {
		return cliSession{}, errors.New("会话记录已变化，请同步会话后重试")
	}
	return target, nil
}

func (s cliSession) key() string {
	return s.account + "\x00" + s.endpoint
}

func (b *RealBackend) execAsset(ctx context.Context, s cliSession, script string, input, output any, seconds int) error {
	source, err := b.Host.ReadAsset(script)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	// Isolate imports and variables from the user's notebook namespace.
	code := fmt.Sprintf("exec(%q, {'payload': __import__('json').loads(%q)})", string(source), string(raw))
	result, err := b.cli.ExecPythonContext(ctx, s.name, code, s.options.ConfigPath, s.options.OAuthClientPath, nil, seconds)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var cliErr *cli.ColabCliError
		if errors.As(err, &cliErr) && (cliErr.Kind == cli.ErrAuthRequired || cliErr.Kind == cli.ErrSessionGone) {
			return err
		}
		return errors.New("Colab CLI 任务失败，请检查会话状态或稍后重试")
	}
	line, ok := firstMarkerLine(result.Stdout)
	if !ok || json.Unmarshal([]byte(line), output) != nil {
		return errors.New("Colab CLI 未返回完整的任务结果")
	}
	return nil
}

type taskTransport struct {
	backend *RealBackend
	session cliSession
	port    int
	initErr error
}

func (b *RealBackend) TaskClient(session string, port int) *http.Client {
	target, err := b.cliSession(session)
	return &http.Client{
		Transport: &taskTransport{backend: b, session: target, port: port, initErr: err},
		Timeout:   12 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

var historyPath = regexp.MustCompile(`^/history/[a-zA-Z0-9_-]{1,128}$`)

func allowedTask(req *http.Request, port int) bool {
	u := req.URL
	if port < 1024 || port > 65535 || port == 8080 || u.Scheme != "http" ||
		u.Host != fmt.Sprintf("127.0.0.1:%d", port) || u.User != nil || u.Opaque != "" ||
		u.Fragment != "" || u.EscapedPath() != u.Path || (u.RawQuery != "" && u.Path != "/view") {
		return false
	}
	switch req.Method {
	case http.MethodGet:
		switch u.Path {
		case "/v1/models", "/health", "/history", "/queue", "/system_stats":
			return true
		case "/view":
			return allowedOutputQuery(u.RawQuery)
		}
		return historyPath.MatchString(u.Path)
	case http.MethodPost:
		switch u.Path {
		case "/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/responses",
			"/prompt", "/upload/image", "/queue", "/interrupt":
			return true
		}
	}
	return false
}

func allowedOutputQuery(raw string) bool {
	query, err := url.ParseQuery(raw)
	if err != nil || query.Get("filename") == "" {
		return false
	}
	for key, values := range query {
		value := values[0]
		if len(values) != 1 || strings.ContainsAny(value, "\\:\x00\r\n") {
			return false
		}
		switch key {
		case "filename":
			if path.Base(value) != value || value == "." || value == ".." {
				return false
			}
		case "subfolder":
			if value != "" && (path.Clean(value) != value || path.IsAbs(value) || strings.HasPrefix(value, "..")) {
				return false
			}
		case "type":
			if value != "" && value != "output" && value != "temp" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

const maxTaskBytes = 32 << 20

func taskBody(req *http.Request) ([]byte, string, error) {
	if req.Method == http.MethodGet {
		return nil, "", nil
	}
	if req.Body == nil {
		return nil, "", errors.New("缺少任务内容")
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, maxTaskBytes+1))
	if err != nil || len(data) > maxTaskBytes {
		return nil, "", errors.New("任务内容读取失败或超过 32 MiB")
	}
	if req.URL.Path == "/upload/image" {
		ct := req.Header.Get("Content-Type")
		kind, params, err := mime.ParseMediaType(ct)
		if err != nil || kind != "multipart/form-data" || params["boundary"] == "" || strings.ContainsAny(ct, "\r\n") {
			return nil, "", errors.New("参考图需要 multipart/form-data")
		}
		return data, ct, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, "", errors.New("任务内容必须为 JSON 对象")
	}
	if stream, ok := fields["stream"]; ok && string(stream) != "false" {
		return nil, "", errors.New("CLI 单次任务仅支持非流式推理，请设置 stream=false")
	}
	return data, "application/json", nil
}

func (t *taskTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if !allowedTask(req, t.port) {
		return nil, errors.New("CLI 任务仅允许当前模型端口的指定推理接口")
	}
	if t.initErr != nil {
		return nil, t.initErr
	}
	s, err := t.backend.cliSession(t.session.name)
	if err != nil || s.key() != t.session.key() {
		return nil, errors.New("账号或会话已变更，请重新选择模型")
	}
	body, ct, err := taskBody(req)
	if err != nil {
		return nil, err
	}
	ctx := req.Context()
	opts := s.options
	opts.Context = ctx
	remote := "content/cst-task-" + randHex(16) + ".bin"
	// The CLI stores code and stdout in its history. Use the file API for
	// prompts and large images to avoid logging queries or flooding Jupyter.
	if len(body) > 0 {
		file, err := os.CreateTemp("", "colab-task-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(file.Name())
		_, writeErr := file.Write(body)
		if err := file.Close(); err != nil {
			return nil, err
		}
		if writeErr != nil {
			return nil, writeErr
		}
		if err := t.backend.cli.TransferFile(s.name, file.Name(), remote, true, opts); err != nil {
			return nil, err
		}
	}
	payload := map[string]any{"method": req.Method, "port": t.port, "path": req.URL.RequestURI(),
		"contentType": ct, "file": "/" + remote, "limit": maxTaskBytes}
	var result struct {
		Status      int
		ContentType string
		Data        []byte
		File        bool
		Error       string
	}
	err = t.backend.execAsset(ctx, s, "task.py", payload, &result, 620)
	if result.File || (err != nil && len(body) > 0) {
		defer t.backend.cli.RemoveTempFile(s.name, remote, s.options)
	}
	if err != nil {
		return nil, err
	}
	if result.Error != "" {
		return nil, errors.New(result.Error)
	}
	if result.Status < 200 || result.Status > 599 || strings.ContainsAny(result.ContentType, "\r\n") {
		return nil, errors.New("模型返回无效响应")
	}
	if result.File {
		dir, err := os.MkdirTemp("", "colab-result-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(dir)
		file := dir + string(os.PathSeparator) + "result.bin"
		defer os.Remove(file)
		if err := t.backend.cli.TransferFile(s.name, file, remote, false, opts); err != nil {
			return nil, err
		}
		result.Data, err = os.ReadFile(file)
		if err != nil {
			return nil, err
		}
	}
	return &http.Response{
		StatusCode: result.Status, Status: fmt.Sprintf("%d %s", result.Status, http.StatusText(result.Status)),
		Header: http.Header{"Content-Type": {result.ContentType}}, Request: req,
		Body: io.NopCloser(bytes.NewReader(result.Data)), ContentLength: int64(len(result.Data)),
	}, nil
}
