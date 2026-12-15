package images

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"
)

// Target describes a resolved ComfyUI endpoint and its API-format prompt graphs.
type Target struct {
	URL, Alias, Session    string
	Begin                  func() error
	Complete               func(time.Duration, int)
	Workflow, EditWorkflow json.RawMessage
	Mapping, EditMapping   map[string]string
	Client                 *http.Client
}

func (t Target) prompt(p parameters, reference string) ([]byte, error) {
	raw, mapping := t.Workflow, t.Mapping
	if reference != "" {
		raw, mapping = t.EditWorkflow, t.EditMapping
		if mapping["image"] == "" {
			return nil, errors.New("请配置图生图工作流和 image 映射")
		}
	}
	if mapping["prompt"] == "" {
		return nil, errors.New("请配置工作流和 prompt 映射")
	}
	if p.LoRAName != "" && mapping["lora_name"] == "" {
		return nil, errors.New("该工作流缺少 lora_name 映射")
	}
	// Decode a fresh copy for each run. Preserve large seed values in unmapped nodes.
	var graph map[string]map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&graph); err != nil || len(graph) == 0 {
		return nil, errors.New("请配置 ComfyUI API 格式的工作流")
	}
	values := map[string]any{
		"prompt": p.Prompt, "negative_prompt": p.NegativePrompt,
		"width": p.Width, "height": p.Height, "steps": p.Steps, "seed": p.Seed, "cfg": p.CFG,
	}
	if reference != "" {
		values["image"] = reference
	}
	if p.LoRAName != "" {
		values["lora_name"] = p.LoRAName
		values["lora_strength"] = p.LoRAStrength
	}
	for key, value := range values {
		if mapping[key] == "" {
			continue
		}
		id, name, _ := strings.Cut(mapping[key], ".")
		inputs, _ := graph[id]["inputs"].(map[string]any)
		if inputs == nil || name == "" {
			return nil, fmt.Errorf("请检查工作流中的 %s 映射", key)
		}
		inputs[name] = value
	}
	return json.Marshal(map[string]any{"prompt": graph})
}

func (t Target) call(ctx context.Context, endpoint, contentType string, body io.Reader, limit int64) ([]byte, error) {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(t.URL, "/")+endpoint, body)
	if err != nil {
		return nil, errors.New("ComfyUI 地址无效")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	client := t.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法访问 ComfyUI，请检查服务连接")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("ComfyUI %s 返回 HTTP %d，请检查工作流和模型配置", strings.Split(endpoint, "?")[0], res.StatusCode)
	}
	return readLimited(res.Body, limit)
}

func (t Target) upload(ctx context.Context, id string, data []byte) (string, error) {
	format, err := imageFormat(data)
	if err != nil {
		return "", err
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	file, err := writer.CreateFormFile("image", id+"."+format)
	if err != nil {
		return "", err
	}
	if _, err := file.Write(data); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	raw, err := t.call(ctx, "/upload/image", writer.FormDataContentType(), &body, 64<<10)
	if err != nil {
		return "", err
	}
	var uploaded struct{ Name, Subfolder string }
	if json.Unmarshal(raw, &uploaded) != nil || uploaded.Name == "" || !safeName(uploaded.Name) || !safeName(uploaded.Subfolder) {
		return "", errors.New("ComfyUI 返回的参考图路径无效")
	}
	return path.Join(uploaded.Subfolder, uploaded.Name), nil
}

// Some servers interrupt every running job on /interrupt. Check the active ID
// first, and include prompt_id for servers that support targeted interruption.
func (t Target) cancelPrompt(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	remove, _ := json.Marshal(map[string][]string{"delete": {id}})
	t.call(ctx, "/queue", "application/json", bytes.NewReader(remove), 64<<10)
	raw, err := t.call(ctx, "/queue", "", nil, 4<<20)
	var queue struct {
		Running [][]json.RawMessage `json:"queue_running"`
	}
	if err != nil || json.Unmarshal(raw, &queue) != nil || len(queue.Running) != 1 || len(queue.Running[0]) < 2 {
		return
	}
	var current string
	if json.Unmarshal(queue.Running[0][1], &current) == nil && current == id {
		payload, _ := json.Marshal(map[string]string{"prompt_id": id})
		t.call(ctx, "/interrupt", "application/json", bytes.NewReader(payload), 64<<10)
	}
}

type outputImage struct{ Filename, Subfolder, Type string }

type historyEntry struct {
	Status struct {
		Message string `json:"status_str"`
	}
	Outputs map[string]struct{ Images []outputImage }
}

func (t Target) generate(ctx context.Context, p parameters, reference string) (outputImage, error) {
	payload, err := t.prompt(p, reference)
	if err != nil {
		return outputImage{}, err
	}
	raw, err := t.call(ctx, "/prompt", "application/json", bytes.NewReader(payload), 1<<20)
	if err != nil {
		return outputImage{}, err
	}
	var submitted struct {
		ID string `json:"prompt_id"`
	}
	if json.Unmarshal(raw, &submitted) != nil || submitted.ID == "" || !safeName(submitted.ID) {
		return outputImage{}, errors.New("ComfyUI 未返回有效的任务 ID")
	}
	id := submitted.ID
	for {
		raw, err = t.call(ctx, "/history/"+url.PathEscape(id), "", nil, 8<<20)
		if err != nil {
			t.cancelPrompt(id)
			return outputImage{}, err
		}
		var history map[string]historyEntry
		if json.Unmarshal(raw, &history) != nil {
			return outputImage{}, errors.New("ComfyUI 任务记录无效")
		}
		if result, ok := history[id]; ok {
			if result.Status.Message == "error" || result.Status.Message == "interrupted" {
				return outputImage{}, errors.New("ComfyUI 执行失败，请查看服务日志")
			}
			return result.pickImage()
		}
		select {
		case <-ctx.Done():
			t.cancelPrompt(id)
			return outputImage{}, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (h historyEntry) pickImage() (outputImage, error) {
	var ids []string
	for id := range h.Outputs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var preview outputImage
	for _, id := range ids {
		for _, img := range h.Outputs[id].Images {
			if img.Filename == "" || !safeName(img.Filename) || !safeName(img.Subfolder) {
				continue
			}
			switch img.Type {
			case "", "output":
				img.Type = "output"
				return img, nil
			case "temp":
				preview = img
			}
		}
	}
	if preview.Filename == "" {
		return outputImage{}, errors.New("工作流没有输出图片，请检查保存节点")
	}
	return preview, nil
}

func (t Target) download(ctx context.Context, img outputImage, remaining int64) ([]byte, error) {
	query := url.Values{"filename": {img.Filename}, "subfolder": {img.Subfolder}, "type": {img.Type}}
	return t.call(ctx, "/view?"+query.Encode(), "", nil, min(remaining, maxOutput))
}
