package hf

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/echohuhu/colab-studio/internal/proxy"
	"github.com/echohuhu/colab-studio/internal/quant"
	"github.com/echohuhu/colab-studio/internal/types"
)

const (
	hfOrigin       = "https://huggingface.co"
	hfMirrorOrigin = "https://hf-mirror.com"
)

var repoIDRegex = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

type CuratedPreset struct {
	Repo        string
	Description string
	Files       []types.GgufFileEntry
	Metadata    types.GgufMetadata
}

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

var CuratedPresets = map[string]CuratedPreset{
	"orcarouter/Qwen3.8-27B-Uncensored-GGUF": {
		Repo:        "orcarouter/Qwen3.8-27B-Uncensored-GGUF",
		Description: "Qwen3.8-27B 去除拒绝机制版本（混合线性注意力 + 全注意力 + MTP + 原生视觉 mmproj）",
		Files: []types.GgufFileEntry{
			{Path: "Qwen3.8-27B-Uncensored-F16.gguf", Size: 54_400_000_000},
			{Path: "Qwen3.8-27B-Uncensored-Q8_0.gguf", Size: 28_900_000_000},
			{Path: "Qwen3.8-27B-Uncensored-Q6_K.gguf", Size: 22_300_000_000},
			{Path: "Qwen3.8-27B-Uncensored-Q5_K_M.gguf", Size: 19_200_000_000},
			{Path: "Qwen3.8-27B-Uncensored-Q4_K_M.gguf", Size: 16_800_000_000},
			{Path: "Qwen3.8-27B-Uncensored-IQ4_XS.gguf", Size: 15_300_000_000},
			{Path: "Qwen3.8-27B-Uncensored-Q3_K_M.gguf", Size: 13_400_000_000},
			{Path: "Qwen3.8-27B-Uncensored-IQ3_M.gguf", Size: 12_100_000_000},
			{Path: "mmproj-Qwen3.8-27B-Uncensored-f16.gguf", Size: 950_000_000},
		},
		Metadata: types.GgufMetadata{
			Architecture:    "qwen35",
			ContextLength:   intPtr(262144),
			KvBytesPerToken: int64Ptr(65536),
			HasMtp:          true,
		},
	},
	"Qwen/Qwen3-8B-GGUF": {
		Repo:        "Qwen/Qwen3-8B-GGUF",
		Description: "Qwen3 8B 官方 GGUF 轻量推理模型（T4 / L4 畅跑）",
		Files: []types.GgufFileEntry{
			{Path: "Qwen3-8B-Q8_0.gguf", Size: 8_710_000_000},
			{Path: "Qwen3-8B-Q6_K.gguf", Size: 6_730_000_000},
			{Path: "Qwen3-8B-Q5_K_M.gguf", Size: 5_850_000_000},
			{Path: "Qwen3-8B-Q4_K_M.gguf", Size: 5_030_000_000},
		},
		Metadata: types.GgufMetadata{
			Architecture:    "qwen3",
			ContextLength:   intPtr(40960),
			KvBytesPerToken: int64Ptr(147456),
			HasMtp:          false,
		},
	},
}

type originCandidate struct {
	origin string
	label  string
}

func candidateOrigins(pref string) []originCandidate {
	switch pref {
	case "huggingface":
		return []originCandidate{{origin: hfOrigin, label: "huggingface"}}
	case "hf-mirror":
		return []originCandidate{{origin: hfMirrorOrigin, label: "hf-mirror"}}
	default:
		return []originCandidate{
			{origin: hfOrigin, label: "huggingface"},
			{origin: hfMirrorOrigin, label: "hf-mirror"},
		}
	}
}

func ValidateRepoID(repo string) (string, error) {
	trimmed := strings.TrimSpace(repo)
	if !repoIDRegex.MatchString(trimmed) {
		return "", fmt.Errorf(`无效的 Hugging Face 仓库名 %q，应为 owner/name 格式`, repo)
	}
	return trimmed, nil
}

type InspectOptions struct {
	HfToken     string
	HfEndpoint  string
	ProxyURL    string
	Quant       string
	Revision    string
	LazyMode    string
	Ctx         int
	Kv          string
	MmprojPref  string
	OfflineOnly bool
}

type SearchResult struct {
	ID        string `json:"id"`
	Downloads int64  `json:"downloads"`
	Likes     int64  `json:"likes"`
}

func setCommonHeaders(req *http.Request, hfToken string) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "colab-studio/0.1.0")
	if hfToken != "" && req.URL.Scheme == "https" && req.URL.Host == "huggingface.co" {
		req.Header.Set("Authorization", "Bearer "+hfToken)
	}
}

type httpFatalError struct {
	msg string
}

func (e *httpFatalError) Error() string { return e.msg }

// The llama.cpp worker leaves Qwen4's dedicated embedding shard on disk.
// Keep the download sizes intact for the template editor.
func residentVariants(variants []types.GgufVariant, files []types.GgufFileEntry, lazyMode string) []types.GgufVariant {
	if lazyMode == "off" {
		return variants
	}
	sizes := make(map[string]int64, len(files))
	for _, file := range files {
		sizes[file.Path] = file.Size
	}
	resident := append([]types.GgufVariant(nil), variants...)
	for i, variant := range resident {
		shards := variant.Files
		if len(shards) == 2 && strings.HasPrefix(strings.ToLower(path.Base(shards[0])), "qwen4-35b-a3b-") &&
			sizes[shards[1]] == 11_520_258_240 {
			resident[i].Size = sizes[shards[0]]
		}
	}
	return resident
}

func InspectRepo(rawRepo string, opts InspectOptions) (types.HfRepoInspection, error) {
	repo, err := ValidateRepoID(rawRepo)
	if err != nil {
		return types.HfRepoInspection{}, err
	}
	mmprojPref := opts.MmprojPref
	if mmprojPref == "" {
		mmprojPref = "auto"
	}

	revision := strings.TrimSpace(opts.Revision)
	if revision == "" {
		revision = "main"
	}
	if revision == "." || revision == ".." {
		return types.HfRepoInspection{}, errors.New("无效的仓库版本")
	}
	revision = url.PathEscape(revision)
	finalize := func(source string, files []types.GgufFileEntry, meta types.GgufMetadata, warning string, gated bool) types.HfRepoInspection {
		variants, mmprojFiles := quant.GroupGgufFiles(files)
		chosen := quant.PickMmproj(mmprojFiles, mmprojPref)
		var mmBytes int64
		var chosenPath *string
		if chosen != nil {
			mmBytes = chosen.Size
			p := chosen.Path
			chosenPath = &p
		}
		resident := residentVariants(variants, files, opts.LazyMode)
		matrix := quant.EstimateMatrixForGpus(resident, meta, opts.Quant, opts.Ctx, opts.Kv, mmBytes)
		if files == nil {
			files = make([]types.GgufFileEntry, 0)
		}
		return types.HfRepoInspection{
			Repo:           repo,
			Source:         source,
			Gated:          gated,
			Files:          files,
			Variants:       variants,
			MmprojFiles:    mmprojFiles,
			SelectedMmproj: chosenPath,
			Metadata:       meta,
			GpuMatrix:      matrix,
			Warning:        warning,
		}
	}

	if !opts.OfflineOnly {
		client := proxy.NewHTTPClient(opts.ProxyURL, 8*time.Second)
		for _, cand := range candidateOrigins(opts.HfEndpoint) {
			treeURL := fmt.Sprintf("%s/api/models/%s/tree/%s?recursive=true", cand.origin, repo, revision)
			req, err := http.NewRequest(http.MethodGet, treeURL, nil)
			if err != nil {
				continue
			}
			setCommonHeaders(req, opts.HfToken)
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
			_ = resp.Body.Close()

			if resp.StatusCode == http.StatusNotFound {
				return types.HfRepoInspection{}, &httpFatalError{
					msg: fmt.Sprintf("Hugging Face 上未找到仓库 %s 或版本 %s (HTTP 404)", repo, revision),
				}
			}
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				return types.HfRepoInspection{}, &httpFatalError{
					msg: fmt.Sprintf("仓库 %s 需要认证或授权 (HTTP %d)，请在账号/设置中配置 Hugging Face Token", repo, resp.StatusCode),
				}
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 || readErr != nil {
				continue
			}

			var tree []struct {
				Type string `json:"type"`
				Path string `json:"path"`
				Size int64  `json:"size"`
				Lfs  *struct {
					Size int64 `json:"size"`
				} `json:"lfs"`
			}
			if err := json.Unmarshal(bodyBytes, &tree); err != nil {
				continue
			}

			files := make([]types.GgufFileEntry, 0)
			for _, item := range tree {
				if item.Type == "file" && strings.HasSuffix(strings.ToLower(item.Path), ".gguf") {
					sz := item.Size
					if item.Lfs != nil && item.Lfs.Size > 0 {
						sz = item.Lfs.Size
					}
					files = append(files, types.GgufFileEntry{Path: item.Path, Size: sz})
				}
			}

			variants, _ := quant.GroupGgufFiles(files)
			meta := types.GgufMetadata{HasMtp: false}
			gated := false

			if len(variants) > 0 {
				primary := make([]types.GgufVariant, 0, len(variants))
				for _, v := range variants {
					if !strings.HasPrefix(v.Quant, "NOMTP-") {
						primary = append(primary, v)
					}
				}
				sample := primary
				if len(sample) == 0 {
					sample = variants
				}
				smallestFile := sample[len(sample)-1].Files[0]
				parts := strings.Split(smallestFile, "/")
				for i, p := range parts {
					parts[i] = url.PathEscape(p)
				}
				headerURL := fmt.Sprintf("%s/%s/resolve/%s/%s", cand.origin, repo, revision, strings.Join(parts, "/"))
				if hreq, err := http.NewRequest(http.MethodGet, headerURL, nil); err == nil {
					setCommonHeaders(hreq, opts.HfToken)
					hreq.Header.Set("Range", "bytes=0-2097151")
					if hresp, err := client.Do(hreq); err == nil {
						if hresp.StatusCode == http.StatusUnauthorized || hresp.StatusCode == http.StatusForbidden {
							gated = true
						} else if hresp.StatusCode == http.StatusOK || hresp.StatusCode == http.StatusPartialContent {
							buf, _ := io.ReadAll(io.LimitReader(hresp.Body, 2*1024*1024+1024))
							meta = quant.ExtractGgufMetadata(quant.ParseGgufMetadata(buf))
						}
						_ = hresp.Body.Close()
					}
				}
			}

			return finalize(cand.label, files, meta, "", gated), nil
		}
	}

	if preset, ok := CuratedPresets[repo]; ok && revision == "main" {
		warn := "无法直连 Hugging Face / 镜像站，已降级为内置预置元数据估算显存"
		if opts.OfflineOnly {
			warn = "演示模式：使用内置预置元数据计算显存矩阵"
		}
		filesCopy := make([]types.GgufFileEntry, len(preset.Files))
		copy(filesCopy, preset.Files)
		return finalize("curated-offline", filesCopy, preset.Metadata, warn, false), nil
	}

	return types.HfRepoInspection{}, errors.New(fmt.Sprintf("无法访问 Hugging Face 仓库 %s（已自动尝试主站与 hf-mirror.com 镜像），请检查网络或代理设置", repo))
}

func SearchModels(query string, hfEndpoint string, proxyURL string, hfToken string) []SearchResult {
	q := strings.TrimSpace(query)
	if q == "" {
		out := make([]SearchResult, 0, len(CuratedPresets))
		idx := 0
		for _, p := range CuratedPresets {
			out = append(out, SearchResult{
				ID:        p.Repo,
				Downloads: int64(50000 - idx*10000),
				Likes:     int64(800 - idx*200),
			})
			idx++
		}
		return out
	}

	client := proxy.NewHTTPClient(proxyURL, 8*time.Second)
	for _, cand := range candidateOrigins(hfEndpoint) {
		searchURL := fmt.Sprintf("%s/api/models?search=%s&filter=gguf&sort=downloads&direction=-1&limit=12", cand.origin, url.QueryEscape(q))
		req, err := http.NewRequest(http.MethodGet, searchURL, nil)
		if err != nil {
			continue
		}
		setCommonHeaders(req, hfToken)
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			continue
		}
		var rows []struct {
			ID        string `json:"id"`
			Downloads int64  `json:"downloads"`
			Likes     int64  `json:"likes"`
		}
		if err := json.Unmarshal(body, &rows); err != nil {
			continue
		}
		out := make([]SearchResult, 0, len(rows))
		for _, r := range rows {
			if r.ID != "" {
				out = append(out, SearchResult{ID: r.ID, Downloads: r.Downloads, Likes: r.Likes})
			}
		}
		return out
	}

	lower := strings.ToLower(q)
	out := make([]SearchResult, 0)
	for _, p := range CuratedPresets {
		if strings.Contains(strings.ToLower(p.Repo), lower) {
			out = append(out, SearchResult{ID: p.Repo, Downloads: 42000, Likes: 600})
		}
	}
	return out
}
