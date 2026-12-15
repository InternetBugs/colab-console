package images

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

const (
	maxUpload = 16 << 20
	maxOutput = 32 << 20
	maxBatch  = 64 << 20
	maxCount  = 10
	maxSeed   = 1<<53 - 1 // Preserve exact values when round-tripping through JS.
)

var errTooLarge = errors.New("图片或请求体过大")

type parameters struct {
	Model          string  `json:"model"`
	Prompt         string  `json:"prompt"`
	NegativePrompt string  `json:"negative_prompt"`
	Width          int     `json:"width"`
	Height         int     `json:"height"`
	Steps          int     `json:"steps"`
	Seed           int64   `json:"seed"`
	CFG            float64 `json:"cfg"`
	LoRAName       string  `json:"lora_name"`
	LoRAStrength   float64 `json:"lora_strength"`
	N              int     `json:"n"`
}

type request struct {
	parameters
	Size           string `json:"size"`
	ResponseFormat string `json:"response_format"`
	Image          string `json:"image"`
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, errTooLarge
	}
	return data, err
}

func imageFormat(data []byte) (string, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") {
		return "", errors.New("请使用有效的 PNG 或 JPEG 图片")
	}
	if config.Width > 8192 || config.Height > 8192 || config.Width <= 0 || config.Height <= 0 {
		return "", errors.New("图片宽高不能超过 8192 像素")
	}
	return format, nil
}

func parseRequest(w http.ResponseWriter, r *http.Request) (request, []byte, error) {
	req := request{
		parameters:     parameters{Width: 1024, Height: 1024, Steps: 20, Seed: -1, CFG: 7, LoRAStrength: 1, N: 1},
		ResponseFormat: "url",
	}
	var data []byte
	var err error
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind == "multipart/form-data" {
		r.Body = http.MaxBytesReader(w, r.Body, maxUpload+(128<<10))
		data, err = req.parseForm(r)
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, int64(base64.StdEncoding.EncodedLen(maxUpload))+(128<<10))
		decoder := json.NewDecoder(r.Body)
		err = decoder.Decode(&req)
		if err == nil {
			err = decoder.Decode(new(any))
			if err == io.EOF {
				err = nil
			} else if err == nil {
				err = errors.New("请求只能包含一个 JSON 对象")
			}
		}
	}
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return req, nil, errTooLarge
		}
		return req, nil, fmt.Errorf("无法读取图片请求: %w", err)
	}
	if req.Image != "" {
		encoded := req.Image
		if strings.HasPrefix(encoded, "data:") {
			_, encoded, _ = strings.Cut(encoded, ",")
		}
		data, err = base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(data) == 0 {
			return req, nil, errors.New("image 需要使用 Base64 编码")
		}
		req.Image = ""
	}
	if len(data) > maxUpload {
		return req, nil, errTooLarge
	}
	if data != nil {
		if _, err := imageFormat(data); err != nil {
			return req, nil, err
		}
	}
	err = req.validate()
	return req, data, err
}

func (req *request) parseForm(r *http.Request) ([]byte, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, err
	}
	var imageData []byte
	fields := make(map[string]json.RawMessage)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		name := part.FormName()
		if name == "image" || name == "image[]" || name == "image[0]" {
			if imageData != nil {
				return nil, errors.New("只支持一张参考图")
			}
			imageData, err = readLimited(part, maxUpload)
			if err != nil {
				return nil, err
			}
			continue
		}
		if part.FileName() != "" || name == "mask" {
			return nil, errors.New("仅支持 image 参考图文件")
		}
		value, err := readLimited(part, 32<<10)
		if err != nil {
			return nil, err
		}
		switch name {
		case "width", "height", "n", "steps", "seed", "cfg", "lora_strength":
			if len(value) == 0 || !json.Valid(value) {
				return nil, fmt.Errorf("%s 需要数字", name)
			}
			fields[name] = value
		case "prompt", "negative_prompt", "model", "size", "response_format", "lora_name":
			fields[name], _ = json.Marshal(string(value))
		}
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return imageData, json.Unmarshal(raw, req)
}

func (req *request) validate() error {
	req.Model = strings.TrimSpace(req.Model)
	req.Prompt = strings.TrimSpace(req.Prompt)
	req.LoRAName = strings.TrimSpace(req.LoRAName)
	if req.Size != "" && req.Size != "auto" {
		width, height, _ := strings.Cut(strings.ToLower(req.Size), "x")
		req.Width, _ = strconv.Atoi(width)
		req.Height, _ = strconv.Atoi(height)
	}
	switch {
	case req.Prompt == "" || len(req.Prompt) > 32768 || len(req.NegativePrompt) > 32768:
		return errors.New("请输入提示词，每段最多 32 KiB")
	case len(req.Model) > 512 || len(req.LoRAName) > 512 || !safeName(req.LoRAName):
		return errors.New("模型或 LoRA 名称无效")
	case req.Width < 64 || req.Height < 64 || req.Width > 4096 || req.Height > 4096:
		return errors.New("尺寸格式为 1024x1024，宽高范围 64–4096")
	case req.Steps < 1 || req.Steps > 150 || req.CFG < 0 || req.CFG > 100:
		return errors.New("步数范围 1–150，CFG 范围 0–100")
	case req.LoRAStrength < -10 || req.LoRAStrength > 10:
		return errors.New("LoRA 权重范围 -10–10")
	case req.N < 1 || req.N > maxCount:
		return errors.New("每次可生成 1–10 张图片")
	case req.Seed < -1 || req.Seed > maxSeed:
		return errors.New("种子范围 -1–9007199254740991")
	case req.ResponseFormat != "url" && req.ResponseFormat != "b64_json":
		return errors.New("response_format 只支持 url 或 b64_json")
	}
	if req.Seed == -1 {
		var seed [8]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return err
		}
		req.Seed = int64(binary.LittleEndian.Uint64(seed[:]) & maxSeed)
	}
	return nil
}

// ComfyUI allows nested model and output folders, always relative to its own root.
func safeName(name string) bool {
	if name == "" {
		return true
	}
	if strings.ContainsAny(name, ":\x00\r\n") {
		return false
	}
	for _, segment := range strings.Split(strings.ReplaceAll(name, `\`, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}
