package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const driveRoot = "/content/drive/MyDrive/ColabStudio/"

var driveRequired = errors.New("请在「Drive 缓存 → 实例挂载」选择当前会话，用同一个 Google 账号授权，点击「已授权，继续」后重试")

func driveInputs(inputs map[string]any) (bool, error) {
	source, _ := inputs["drive_source"].(string)
	needsDrive := strings.TrimSpace(source) != ""
	if needsDrive && (inputs["model_url"] != nil || inputs["checkpoint_url"] != nil) {
		return false, errors.New("请选择 Drive 文件或下载链接中的一种来源")
	}
	for _, name := range []string{"models_json", "loras_json"} {
		raw, _ := inputs[name].(string)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var files []struct {
			Source string `json:"drive_source"`
			URL    string `json:"model_url"`
			Path   string `json:"path"`
			Name   string `json:"filename"`
		}
		if json.Unmarshal([]byte(raw), &files) != nil || files == nil {
			return false, errors.New("模型和 LoRA 文件需要 JSON 数组")
		}
		for i, file := range files {
			if file.Source != "" && file.URL != "" || file.Source == "" && file.URL == "" && file.Path == "" && file.Name == "" {
				return false, fmt.Errorf("%s 第 %d 项需要指定一种有效的文件来源", name, i+1)
			}
			needsDrive = needsDrive || file.Source != ""
		}
	}
	return needsDrive, nil
}

type driveRequest struct {
	Session   string          `json:"session"`
	AccountID string          `json:"accountId"`
	Endpoint  string          `json:"endpoint"`
	Paths     []string        `json:"paths"`
	Days      int             `json:"days"`
	Pinned    bool            `json:"pinned"`
	Name      string          `json:"name"`
	Workflow  json.RawMessage `json:"workflow,omitempty"`
}

type driveResult struct {
	Mounted bool            `json:"mounted"`
	AuthURL string          `json:"authUrl,omitempty"`
	Files   json.RawMessage `json:"files,omitempty"`
	Total   int64           `json:"total"`
	Free    int64           `json:"free"`
	Size    int64           `json:"size,omitempty"`
	Saved   string          `json:"saved,omitempty"`
	Error   string          `json:"error,omitempty"`
}

func (b *RealBackend) driveExec(ctx context.Context, s cliSession, args map[string]any) (driveResult, error) {
	var result driveResult
	current, err := b.cliSession(s.name)
	if err != nil || current.key() != s.key() {
		return result, errors.New("当前账号或会话已变更，请重新选择")
	}
	timeout := 60
	if args["action"] == "verify" {
		timeout = 600
	}
	if err := b.execAsset(ctx, s, "drive.py", args, &result, timeout); err != nil {
		return result, err
	}
	if result.Error != "" {
		return result, errors.New(result.Error)
	}
	return result, nil
}

func (b *RealBackend) mountDrive(ctx context.Context, s cliSession) (driveResult, error) {
	if authURL, pending := b.cli.PendingDrive(s.key()); !pending {
		probe, err := b.driveExec(ctx, s, map[string]any{"action": "probe"})
		if err != nil || probe.Mounted {
			return probe, err
		}
	} else if authURL != "" {
		return driveResult{AuthURL: authURL}, nil
	}
	authURL, err := b.cli.MountDrive(s.key(), s.name, s.options)
	if err != nil || authURL != "" {
		return driveResult{AuthURL: authURL}, err
	}
	// drivemount can exit successfully after printing a kernel-side error.
	probe, err := b.driveExec(ctx, s, map[string]any{"action": "probe"})
	if err == nil && !probe.Mounted {
		err = driveRequired
	}
	return probe, err
}

func (b *RealBackend) EnsureDrive(session string) error {
	s, err := b.cliSession(session)
	if err != nil {
		return err
	}
	result, err := b.mountDrive(context.Background(), s)
	if err == nil && !result.Mounted {
		return driveRequired
	}
	return err
}

func (b *RealBackend) ExportToDrive(session, localFile string) error {
	s, err := b.cliSession(session)
	if err != nil {
		return err
	}
	_, err = b.storeDriveFile(context.Background(), s, localFile, filepath.Base(localFile), "outputs")
	return err
}

func (b *RealBackend) storeDriveFile(ctx context.Context, s cliSession, file, name, category string) (driveResult, error) {
	file, err := filepath.Abs(file)
	if err != nil {
		return driveResult{}, err
	}
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || name == "" || path.Base(name) != name || strings.HasPrefix(name, ".") {
		return driveResult{}, errors.New("导出文件无效")
	}
	mount, err := b.mountDrive(ctx, s)
	if err != nil {
		return driveResult{}, err
	}
	if !mount.Mounted {
		return mount, driveRequired
	}
	remote := "content/cst-export-" + randHex(16) + ".bin"
	opts := s.options
	opts.Context = ctx
	defer b.cli.RemoveTempFile(s.name, remote, s.options)
	if err := b.cli.TransferFile(s.name, file, remote, true, opts); err != nil {
		return driveResult{}, err
	}
	result, err := b.driveExec(ctx, s, map[string]any{
		"action": "store", "source": "/" + remote, "size": info.Size(), "name": name, "category": category,
	})
	if err == nil && (!result.Mounted || result.Saved == "") {
		err = driveRequired
	}
	return result, err
}

func (b *RealBackend) DriveHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasPrefix(r.URL.Path, "/api/drive/cloud/") {
			b.cloudDrive(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "请使用 POST"})
			return
		}
		var req driveRequest
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		reader := http.MaxBytesReader(w, r.Body, 3<<20)
		if media != "application/json" || json.NewDecoder(reader).Decode(&req) != nil || req.Session == "" {
			writeJSON(w, 400, map[string]string{"error": "请选择会话并提交有效的 JSON"})
			return
		}
		s, err := b.cliSession(req.Session)
		if err != nil || req.AccountID != s.account || req.Endpoint != s.endpoint {
			writeJSON(w, 409, map[string]string{"error": "请选择当前账号的活动会话，并刷新会话状态"})
			return
		}
		action := strings.TrimPrefix(r.URL.Path, "/api/drive/")
		result, err := b.driveAction(w, r, s, action, req)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if action != "download" {
			writeJSON(w, 200, result)
		}
	})
}

func (b *RealBackend) driveAction(w http.ResponseWriter, r *http.Request, s cliSession, action string, req driveRequest) (driveResult, error) {
	ctx := r.Context()
	switch action {
	case "mount":
		mount, err := b.mountDrive(ctx, s)
		if err != nil || !mount.Mounted {
			return mount, err
		}
		action = "list"
	case "continue", "cancel":
		err := b.cli.FinishDrive(s.key(), action == "cancel")
		if err != nil || action == "cancel" {
			return driveResult{}, err
		}
		action = "list"
	case "list":
		if authURL, pending := b.cli.PendingDrive(s.key()); pending {
			return driveResult{AuthURL: authURL}, nil
		}
	case "pin", "download", "delete", "expire":
		if len(req.Paths) == 0 || ((action == "pin" || action == "download") && len(req.Paths) != 1) ||
			(action == "expire" && (req.Days < 1 || req.Days > 3650)) {
			return driveResult{}, errors.New("请选择文件和有效的过期天数")
		}
		for _, name := range req.Paths {
			dir, _, ok := strings.Cut(name, "/")
			if !ok || (dir != "models" && dir != "outputs" && dir != "workflows") ||
				path.Clean(name) != name || strings.ContainsAny(name, "\\\x00\r\n") {
				return driveResult{}, errors.New("文件路径无效")
			}
		}
	case "workflow":
		if !strings.HasSuffix(strings.ToLower(req.Name), ".json") || len(req.Workflow) == 0 || req.Workflow[0] != '{' {
			return driveResult{}, errors.New("请选择 JSON 格式的工作流文件")
		}
		tmp, err := os.CreateTemp("", "workflow-*.json")
		if err != nil {
			return driveResult{}, err
		}
		defer os.Remove(tmp.Name())
		_, writeErr := tmp.Write(req.Workflow)
		if err := tmp.Close(); err != nil {
			return driveResult{}, err
		}
		if writeErr != nil {
			return driveResult{}, writeErr
		}
		return b.storeDriveFile(ctx, s, tmp.Name(), req.Name, "workflows")
	case "verify":
	default:
		return driveResult{}, errors.New("未知的 Drive 操作")
	}
	result, err := b.driveExec(ctx, s, map[string]any{
		"action": action, "paths": req.Paths, "days": req.Days, "pinned": req.Pinned,
	})
	if err != nil {
		return result, err
	}
	if !result.Mounted && r.URL.Path != "/api/drive/list" {
		return result, driveRequired
	}
	if action == "download" {
		err = b.downloadDrive(ctx, w, s, req.Paths[0], result.Size)
	}
	return result, err
}

func (b *RealBackend) downloadDrive(ctx context.Context, w http.ResponseWriter, s cliSession, name string, size int64) error {
	dir, err := os.MkdirTemp("", "drive-download-*")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	local := filepath.Join(dir, "download.bin")
	defer os.Remove(local)
	s.options.Context = ctx
	if err := b.cli.TransferFile(s.name, local, strings.TrimPrefix(driveRoot+name, "/"), false, s.options); err != nil {
		return err
	}
	file, err := os.Open(local)
	if err != nil {
		return err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || info.Size() != size {
		return errors.New("下载不完整，请刷新后再试")
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = file.WriteTo(w)
	return nil
}
