package catalog

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/echohuhu/colab-studio/internal/console"
	"github.com/echohuhu/colab-studio/internal/types"
)

//go:embed catalog.json
var builtins []byte

type Template struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Alias            string            `json:"alias"`
	Description      string            `json:"description"`
	GPU              types.Accelerator `json:"gpu"`
	SizeGB           float64           `json:"sizeGB"`
	Released         string            `json:"released"`
	Gated            bool              `json:"gated"`
	Repo             string            `json:"repo"`
	Revision         string            `json:"revision"`
	PluginID         string            `json:"pluginId"`
	Inputs           map[string]any    `json:"inputs"`
	Favorite         bool              `json:"favorite"`
	Builtin          bool              `json:"builtin"`
	FallbackDownload bool              `json:"fallbackDownload"`
	Workflow         json.RawMessage   `json:"workflow,omitempty"`
	EditWorkflow     json.RawMessage   `json:"editWorkflow,omitempty"`
	Mapping          map[string]string `json:"mapping,omitempty"`
	EditMapping      map[string]string `json:"editMapping,omitempty"`
}

func (t Template) Validate() error {
	if !console.ValidID(t.ID) || strings.TrimSpace(t.Alias) == "" || strings.TrimSpace(t.Name) == "" || t.PluginID == "" || t.Inputs == nil {
		return errors.New("模板需要有效的 ID、名称、模型别名、插件和参数")
	}
	switch t.GPU {
	case "T4", "L4", "G4", "A100", "H100", "NONE", "V5E1", "V6E1":
	default:
		return errors.New("请选择支持的计算设备")
	}
	for k, v := range t.Inputs {
		switch v.(type) {
		case string, bool, float64:
		default:
			return fmt.Errorf("参数 %s 需要文本、布尔值或数字", k)
		}
		switch strings.ToLower(k) {
		case "hf_token", "api_key", "token", "password":
			return errors.New("请在账号设置里保存密钥")
		}
	}
	return nil
}

func List(db *console.Store) ([]Template, error) {
	var entries []Template
	if err := json.Unmarshal(builtins, &entries); err != nil {
		return nil, err
	}
	var online []Template
	if db.Get("catalog", "online", &online) == nil && len(online) > 0 {
		entries = online
	}
	for i := range entries {
		entries[i].Builtin = true
	}
	records, err := db.List("template")
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		var t Template
		if err := json.Unmarshal(record, &t); err != nil {
			return nil, err
		}
		entries = append(entries, t)
	}
	for i := range entries {
		_ = db.Get("favorite", entries[i].ID, &entries[i].Favorite)
	}
	return entries, nil
}

func Refresh(ctx context.Context, db *console.Store) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://raw.githubusercontent.com/InternetBugs/colab-console/main/internal/catalog/catalog.json", nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("模板更新失败，HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	var templates []Template
	if err := json.Unmarshal(data, &templates); err != nil || len(templates) == 0 {
		return errors.New("在线模板清单无效")
	}
	seen := map[string]bool{}
	for _, t := range templates {
		if err := t.Validate(); err != nil {
			return err
		}
		if seen[t.ID] || db.Get("template", t.ID, &Template{}) == nil {
			return fmt.Errorf("重复的模板 ID %s", t.ID)
		}
		seen[t.ID] = true
	}
	return db.Put("catalog", "online", templates)
}

var hfRepo = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)

// Use the Hub's auth check before allocating a billable VM. A public
// model card alone does not establish read access to gated weights.
func (t Template) CheckAccess(ctx context.Context, token string) error {
	if !t.Gated {
		return nil
	}
	// A direct source replaces the first model only. ComfyUI can still
	// need gated encoders, VAEs and LoRAs from other repositories.
	direct := false
	for _, key := range []string{"drive_source", "model_url", "checkpoint_url"} {
		value, _ := t.Inputs[key].(string)
		direct = direct || strings.TrimSpace(value) != ""
	}
	repos := make(map[string]bool)
	for _, key := range []string{"models_json", "loras_json"} {
		raw, _ := t.Inputs[key].(string)
		var files []struct {
			Repo  string `json:"repo"`
			URL   string `json:"model_url"`
			Drive string `json:"drive_source"`
		}
		if raw != "" && (json.Unmarshal([]byte(raw), &files) != nil || files == nil) {
			return fmt.Errorf("%s 需要 JSON 数组", key)
		}
		if key == "models_json" && len(files) == 0 && !direct {
			repos[t.Repo] = true
		}
		for i, file := range files {
			if file.URL != "" || file.Drive != "" || direct && key == "models_json" && i == 0 {
				continue
			}
			repo := file.Repo
			if repo == "" {
				repo = t.Repo
			}
			repos[repo] = true
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for repo := range repos {
		if token == "" || !hfRepo.MatchString(repo) {
			return errors.New("请核对仓库名称，在 Hugging Face 接受模型条款，并在账号页保存读取令牌")
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "https://huggingface.co/api/models/"+repo+"/auth-check", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("请核对 %s 下载权限和 Hugging Face 令牌 (HTTP %d)", repo, res.StatusCode)
		}
	}
	return nil
}
