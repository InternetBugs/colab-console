package plugins

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/echohuhu/colab-studio/internal/quant"
	"github.com/echohuhu/colab-studio/internal/types"
)

var (
	pluginIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	versionRe  = regexp.MustCompile(`^[A-Za-z0-9.+-]{1,32}$`)
	inputIDRe  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	repoIDRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

var allowedNeeds = map[string]bool{"hf_token": true}

var allowedInputTypes = map[string]bool{
	"text":     true,
	"number":   true,
	"bool":     true,
	"select":   true,
	"secret":   true,
	"hf-model": true,
}

var allowedAccelerators = map[types.Accelerator]bool{
	types.AcceleratorNone: true,
	types.AcceleratorT4:   true,
	types.AcceleratorL4:   true,
	types.AcceleratorG4:   true,
	types.AcceleratorA100: true,
	types.AcceleratorH100: true,
	types.AcceleratorV5E1: true,
	types.AcceleratorV6E1: true,
}

var allowedTopKeys = map[string]bool{
	"api":         true,
	"id":          true,
	"version":     true,
	"needs":       true,
	"name":        true,
	"description": true,
	"provision":   true,
	"inputs":      true,
	"run":         true,
	"stages":      true,
	"endpoints":   true,
	"keep":        true,
}

var bundledIDSet = map[string]bool{
	"llama-cpp": true,
	"ollama":    true,
	"vllm":      true,
	"comfyui":   true,
}

func assertLocalizedText(val any, field string) (types.LocalizedText, error) {
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s 必须是多语言对象（至少包含 en）", field)
	}
	en, _ := obj["en"].(string)
	if strings.TrimSpace(en) == "" {
		return nil, fmt.Errorf("%s.en 不能为空", field)
	}
	res := make(types.LocalizedText, len(obj))
	for k, v := range obj {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s.%s 必须是字符串", field, k)
		}
		res[k] = s
	}
	return res, nil
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int64(x), true
	default:
		return 0, false
	}
}

func asFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	default:
		return 0, false
	}
}

func asMapSlice(v any) []map[string]any {
	switch arr := v.(type) {
	case []map[string]any:
		return arr
	case []any:
		out := make([]map[string]any, 0, len(arr))
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func ensureNoSymlinks(dirPath string, filePath string) error {
	ds, err := os.Lstat(dirPath)
	if err != nil {
		return err
	}
	if ds.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("插件目录不能是软链接: %s", dirPath)
	}
	fsInfo, err := os.Lstat(filePath)
	if err != nil {
		return err
	}
	if fsInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("插件文件不能是软链接: %s", filePath)
	}
	return nil
}

func parseAndValidateManifest(
	rawToml []byte,
	sourceDir string,
	bundled bool,
	readScript func(scriptRel string) (string, error),
) (types.PluginManifest, error) {
	if len(rawToml) > 64*1024 {
		return types.PluginManifest{}, fmt.Errorf("plugin.toml 超过 64 KiB 限制: %s", sourceDir)
	}

	var doc map[string]any
	if _, err := toml.Decode(string(rawToml), &doc); err != nil {
		return types.PluginManifest{}, fmt.Errorf("解析 plugin.toml 失败: %w", err)
	}
	for k := range doc {
		if !allowedTopKeys[k] {
			return types.PluginManifest{}, fmt.Errorf("plugin.toml 包含未知字段 %q", k)
		}
	}

	apiVer, ok := asInt64(doc["api"])
	if !ok || apiVer != 1 {
		return types.PluginManifest{}, fmt.Errorf("plugin.toml api 必须为 1（当前: %v）", doc["api"])
	}
	id, _ := doc["id"].(string)
	if !pluginIDRe.MatchString(id) {
		return types.PluginManifest{}, fmt.Errorf("无效插件 id: %v", doc["id"])
	}
	ver, _ := doc["version"].(string)
	if !versionRe.MatchString(ver) {
		return types.PluginManifest{}, fmt.Errorf("无效插件 version: %v", doc["version"])
	}

	needs := make([]string, 0)
	if rawNeeds, exists := doc["needs"]; exists {
		arr, ok := rawNeeds.([]any)
		if !ok {
			if strArr, okStr := rawNeeds.([]string); okStr {
				for _, s := range strArr {
					if !allowedNeeds[s] {
						return types.PluginManifest{}, fmt.Errorf("不支持的 capability: %s", s)
					}
					needs = append(needs, s)
				}
			} else {
				return types.PluginManifest{}, fmt.Errorf("needs 必须是字符串数组")
			}
		} else {
			for _, item := range arr {
				s, ok := item.(string)
				if !ok || !allowedNeeds[s] {
					return types.PluginManifest{}, fmt.Errorf("不支持的 capability: %v", item)
				}
				needs = append(needs, s)
			}
		}
	}

	name, err := assertLocalizedText(doc["name"], "name")
	if err != nil {
		return types.PluginManifest{}, err
	}
	var description types.LocalizedText
	if rawDesc, exists := doc["description"]; exists {
		description, err = assertLocalizedText(rawDesc, "description")
		if err != nil {
			return types.PluginManifest{}, err
		}
	}

	rawProv, _ := doc["provision"].(map[string]any)
	accStr := "T4"
	if s, ok := rawProv["accelerator"].(string); ok && s != "" {
		accStr = s
	}
	acc := types.Accelerator(strings.ToUpper(accStr))
	if !allowedAccelerators[acc] {
		return types.PluginManifest{}, fmt.Errorf("无效的 provision.accelerator: %s", acc)
	}
	var minVram int
	if v, ok := asFloat64(rawProv["min_vram_mib"]); ok {
		if v < 0 {
			return types.PluginManifest{}, fmt.Errorf("provision.min_vram_mib 必须 >= 0")
		}
		minVram = int(v)
	}
	if minVram > 0 && (acc == types.AcceleratorNone || acc == types.AcceleratorV5E1 || acc == types.AcceleratorV6E1) {
		return types.PluginManifest{}, fmt.Errorf("min_vram_mib > 0 仅支持 GPU 机型")
	}
	highMem, _ := rawProv["high_mem"].(bool)

	rawRun, _ := doc["run"].(map[string]any)
	scriptRel, ok := rawRun["script"].(string)
	if !ok || scriptRel == "" {
		return types.PluginManifest{}, fmt.Errorf("run.script 为必填项")
	}
	if filepath.IsAbs(scriptRel) || path.IsAbs(scriptRel) || strings.Contains(scriptRel, "..") ||
		(!strings.HasSuffix(scriptRel, ".py") && !strings.HasSuffix(scriptRel, ".sh")) {
		return types.PluginManifest{}, fmt.Errorf("非法的脚本路径 %q（仅允许相对 .py/.sh）", scriptRel)
	}

	scriptContent, err := readScript(scriptRel)
	if err != nil {
		return types.PluginManifest{}, err
	}

	inputs := make([]types.PluginInputDef, 0)
	envKeys := make(map[string]bool)
	numberInputIDs := make(map[string]bool)

	if rawInputs, exists := doc["inputs"]; exists {
		list := asMapSlice(rawInputs)
		if list == nil {
			return types.PluginManifest{}, fmt.Errorf("inputs 必须是对象数组")
		}
		for _, inp := range list {
			inpID, _ := inp["id"].(string)
			if !inputIDRe.MatchString(inpID) {
				return types.PluginManifest{}, fmt.Errorf("无效输入项 id: %v", inp["id"])
			}
			envKey := "PLUGIN_INPUT_" + strings.ReplaceAll(strings.ToUpper(inpID), "-", "_")
			if envKeys[envKey] {
				return types.PluginManifest{}, fmt.Errorf("输入项环境变量名冲突: %s", envKey)
			}
			envKeys[envKey] = true

			inpType, _ := inp["type"].(string)
			if !allowedInputTypes[inpType] {
				return types.PluginManifest{}, fmt.Errorf("无效输入类型: %v", inp["type"])
			}
			if inpType == "secret" && inp["default"] != nil {
				return types.PluginManifest{}, fmt.Errorf("secret 输入 %q 不允许设置 default", inpID)
			}

			var options []string
			if inpType == "select" {
				rawOpts, ok := inp["options"].([]any)
				if !ok || len(rawOpts) == 0 {
					return types.PluginManifest{}, fmt.Errorf("select 输入 %q 必须包含 options", inpID)
				}
				options = make([]string, 0, len(rawOpts))
				inOpts := make(map[string]bool, len(rawOpts))
				for _, x := range rawOpts {
					s := fmt.Sprint(x)
					options = append(options, s)
					inOpts[s] = true
				}
				if inp["default"] != nil && !inOpts[fmt.Sprint(inp["default"])] {
					return types.PluginManifest{}, fmt.Errorf("select 输入 %q 的 default 必须在 options 内", inpID)
				}
			}

			if inpType == "number" {
				numberInputIDs[inpID] = true
				if d, ok := asInt64(inp["default"]); ok && d == 8080 && inpID == "port" {
					return types.PluginManifest{}, fmt.Errorf("VM 端口 8080 已被 Colab 系统占用，禁止作为默认端口")
				}
			}

			lbl, err := assertLocalizedText(inp["label"], fmt.Sprintf("inputs.%s.label", inpID))
			if err != nil {
				return types.PluginManifest{}, err
			}
			var help types.LocalizedText
			if inp["help"] != nil {
				help, err = assertLocalizedText(inp["help"], fmt.Sprintf("inputs.%s.help", inpID))
				if err != nil {
					return types.PluginManifest{}, err
				}
			}

			reqBool, _ := inp["required"].(bool)
			var minPtr, maxPtr *float64
			if v, ok := asFloat64(inp["min"]); ok {
				minPtr = &v
			}
			if v, ok := asFloat64(inp["max"]); ok {
				maxPtr = &v
			}

			inputs = append(inputs, types.PluginInputDef{
				ID:       inpID,
				Type:     inpType,
				Required: reqBool,
				Default:  inp["default"],
				Options:  options,
				Min:      minPtr,
				Max:      maxPtr,
				Label:    lbl,
				Help:     help,
			})
		}
	}

	stages := make([]types.PluginStageDef, 0)
	for _, st := range asMapSlice(doc["stages"]) {
		sid, _ := st["id"].(string)
		if sid == "" {
			return types.PluginManifest{}, fmt.Errorf("stage.id 不能为空")
		}
		lbl, err := assertLocalizedText(st["label"], fmt.Sprintf("stages.%s.label", sid))
		if err != nil {
			return types.PluginManifest{}, err
		}
		stages = append(stages, types.PluginStageDef{ID: sid, Label: lbl})
	}

	endpoints := make([]types.PluginEndpointDef, 0)
	for _, ep := range asMapSlice(doc["endpoints"]) {
		eid, _ := ep["id"].(string)
		if eid == "" {
			return types.PluginManifest{}, fmt.Errorf("endpoint.id 不能为空")
		}
		pVal, hasPort := asInt64(ep["port"])
		pInput, hasPortInput := ep["port_input"].(string)
		if hasPort == hasPortInput {
			return types.PluginManifest{}, fmt.Errorf("endpoint %q 必须且仅能指定 port 或 port_input 之一", eid)
		}
		var portPtr *int
		if hasPort {
			if pVal == 8080 || pVal < 1 || pVal > 65535 {
				return types.PluginManifest{}, fmt.Errorf("endpoint %q 端口 %d 非法（8080 被 Colab 占用）", eid, pVal)
			}
			pi := int(pVal)
			portPtr = &pi
		}
		if hasPortInput && !numberInputIDs[pInput] {
			return types.PluginManifest{}, fmt.Errorf("endpoint %q 引用了不存在的 number 输入 %q", eid, pInput)
		}
		epPath := "/"
		if s, ok := ep["path"].(string); ok && s != "" {
			epPath = s
		}
		epHealth, _ := ep["health"].(string)
		epKind := "http"
		if s, ok := ep["kind"].(string); ok && s != "" {
			epKind = strings.ToLower(s)
		}
		lbl, err := assertLocalizedText(ep["label"], fmt.Sprintf("endpoints.%s.label", eid))
		if err != nil {
			return types.PluginManifest{}, err
		}
		endpoints = append(endpoints, types.PluginEndpointDef{
			ID:        eid,
			Port:      portPtr,
			PortInput: pInput,
			Path:      epPath,
			Health:    epHealth,
			Kind:      epKind,
			Label:     lbl,
		})
	}

	keep := make([]types.PluginKeepDef, 0)
	for _, kp := range asMapSlice(doc["keep"]) {
		kpath, _ := kp["path"].(string)
		if !strings.HasPrefix(kpath, "/") || strings.Contains(kpath, "..") {
			return types.PluginManifest{}, fmt.Errorf("非法 keep.path: %v", kp["path"])
		}
		lbl, err := assertLocalizedText(kp["label"], "keep.label")
		if err != nil {
			return types.PluginManifest{}, err
		}
		keep = append(keep, types.PluginKeepDef{Path: kpath, Label: lbl})
	}

	return types.PluginManifest{
		API:         1,
		ID:          id,
		Version:     ver,
		Needs:       needs,
		Name:        name,
		Description: description,
		Provision: types.PluginProvisionDef{
			Accelerator: acc,
			MinVramMib:  minVram,
			HighMem:     highMem,
		},
		Inputs:        inputs,
		Run:           types.PluginRunDef{Script: scriptRel},
		Stages:        stages,
		Endpoints:     endpoints,
		Keep:          keep,
		SourceDir:     sourceDir,
		Bundled:       bundled,
		Enabled:       true,
		ScriptContent: scriptContent,
	}, nil
}

func ValidatePluginDir(dirPath string, bundled bool) (types.PluginManifest, error) {
	absDir, err := filepath.Abs(dirPath)
	if err != nil {
		return types.PluginManifest{}, err
	}
	tomlPath := filepath.Join(absDir, "plugin.toml")
	if _, err := os.Stat(tomlPath); err != nil {
		return types.PluginManifest{}, fmt.Errorf("缺少 plugin.toml: %s", absDir)
	}
	if err := ensureNoSymlinks(absDir, tomlPath); err != nil {
		return types.PluginManifest{}, err
	}
	rawToml, err := os.ReadFile(tomlPath)
	if err != nil {
		return types.PluginManifest{}, err
	}
	return parseAndValidateManifest(rawToml, absDir, bundled, func(scriptRel string) (string, error) {
		scriptAbs := filepath.Clean(filepath.Join(absDir, filepath.FromSlash(scriptRel)))
		relCheck, err := filepath.Rel(absDir, scriptAbs)
		if err != nil || strings.HasPrefix(relCheck, "..") || filepath.IsAbs(relCheck) {
			return "", fmt.Errorf("非法的脚本路径 %q", scriptRel)
		}
		info, err := os.Stat(scriptAbs)
		if err != nil {
			return "", fmt.Errorf("找不到插件脚本: %s", scriptAbs)
		}
		if err := ensureNoSymlinks(absDir, scriptAbs); err != nil {
			return "", err
		}
		if info.Size() > 512*1024 {
			return "", fmt.Errorf("插件脚本超过 512 KiB 限制: %s", scriptRel)
		}
		b, err := os.ReadFile(scriptAbs)
		if err != nil {
			return "", err
		}
		return string(b), nil
	})
}

func ValidatePluginFS(pluginFS fs.FS, dirName string, bundled bool) (types.PluginManifest, error) {
	tomlPath := path.Join(dirName, "plugin.toml")
	rawToml, err := fs.ReadFile(pluginFS, tomlPath)
	if err != nil {
		return types.PluginManifest{}, fmt.Errorf("缺少 %s: %w", tomlPath, err)
	}
	sourceTag := "embedded://plugins/" + dirName
	return parseAndValidateManifest(rawToml, sourceTag, bundled, func(scriptRel string) (string, error) {
		scriptPath := path.Clean(path.Join(dirName, strings.TrimPrefix(scriptRel, "./")))
		if !strings.HasPrefix(scriptPath, dirName+"/") {
			return "", fmt.Errorf("非法的脚本路径 %q", scriptRel)
		}
		f, err := pluginFS.Open(scriptPath)
		if err != nil {
			return "", fmt.Errorf("找不到插件脚本: %s", scriptPath)
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 512*1024+1))
		if err != nil {
			return "", err
		}
		if len(b) > 512*1024 {
			return "", fmt.Errorf("插件脚本超过 512 KiB 限制: %s", scriptRel)
		}
		return string(b), nil
	})
}

type PluginLoadError struct {
	Dir   string
	Error string
}

func LoadAllPlugins(embeddedRoot fs.FS, userPluginsDir string) ([]types.PluginManifest, []PluginLoadError) {
	plugins := make([]types.PluginManifest, 0)
	seen := make(map[string]bool)
	errs := make([]PluginLoadError, 0)

	if embeddedRoot != nil {
		sub, err := fs.Sub(embeddedRoot, "plugins")
		if err == nil {
			entries, _ := fs.ReadDir(sub, ".")
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, ent := range entries {
				if !ent.IsDir() {
					continue
				}
				m, err := ValidatePluginFS(sub, ent.Name(), true)
				if err != nil {
					errs = append(errs, PluginLoadError{Dir: "embedded://plugins/" + ent.Name(), Error: err.Error()})
					continue
				}
				if !seen[m.ID] {
					seen[m.ID] = true
					plugins = append(plugins, m)
				}
			}
		}
	}

	if userPluginsDir != "" {
		if entries, err := os.ReadDir(userPluginsDir); err == nil {
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, ent := range entries {
				if !ent.IsDir() {
					continue
				}
				dir := filepath.Join(userPluginsDir, ent.Name())
				m, err := ValidatePluginDir(dir, false)
				if err != nil {
					errs = append(errs, PluginLoadError{Dir: dir, Error: err.Error()})
					continue
				}
				if seen[m.ID] {
					continue
				}
				seen[m.ID] = true
				plugins = append(plugins, m)
			}
		}
	}

	return plugins, errs
}

func InstallLocalPlugin(sourceDir string, userPluginsDir string) (types.PluginManifest, error) {
	manifest, err := ValidatePluginDir(sourceDir, false)
	if err != nil {
		return types.PluginManifest{}, err
	}
	if bundledIDSet[manifest.ID] {
		return types.PluginManifest{}, fmt.Errorf("不能覆盖内置插件 %q，请更换 plugin id", manifest.ID)
	}
	if err := os.MkdirAll(userPluginsDir, 0o755); err != nil {
		return types.PluginManifest{}, err
	}
	targetDir := filepath.Join(userPluginsDir, manifest.ID)
	_ = os.RemoveAll(targetDir)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return types.PluginManifest{}, err
	}
	tomlBytes, err := os.ReadFile(filepath.Join(manifest.SourceDir, "plugin.toml"))
	if err != nil {
		return types.PluginManifest{}, err
	}
	if err := os.WriteFile(filepath.Join(targetDir, "plugin.toml"), tomlBytes, 0o644); err != nil {
		return types.PluginManifest{}, err
	}
	scriptTarget := filepath.Join(targetDir, filepath.FromSlash(manifest.Run.Script))
	if err := os.MkdirAll(filepath.Dir(scriptTarget), 0o755); err != nil {
		return types.PluginManifest{}, err
	}
	scriptBytes, err := os.ReadFile(filepath.Join(manifest.SourceDir, filepath.FromSlash(manifest.Run.Script)))
	if err != nil {
		return types.PluginManifest{}, err
	}
	if err := os.WriteFile(scriptTarget, scriptBytes, 0o644); err != nil {
		return types.PluginManifest{}, err
	}
	return ValidatePluginDir(targetDir, false)
}

func ValidateRunInputs(manifest types.PluginManifest, rawInputs map[string]any) (map[string]any, error) {
	out := make(map[string]any)
	for _, def := range manifest.Inputs {
		raw, exists := rawInputs[def.ID]
		if !exists || raw == nil || raw == "" {
			if def.Default != nil {
				raw = def.Default
			} else {
				if def.Required {
					return nil, fmt.Errorf("缺少必填参数: %s", def.ID)
				}
				continue
			}
		}

		switch def.Type {
		case "number":
			nFloat, ok := asFloat64(raw)
			if !ok {
				if s, isStr := raw.(string); isStr {
					parsed, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
					if err == nil {
						nFloat = parsed
						ok = true
					}
				}
			}
			if !ok || math.Trunc(nFloat) != nFloat {
				return nil, fmt.Errorf("参数 %s 必须是整数", def.ID)
			}
			n := int64(nFloat)
			if def.Min != nil && float64(n) < *def.Min {
				return nil, fmt.Errorf("参数 %s 不能小于 %v", def.ID, *def.Min)
			}
			if def.Max != nil && float64(n) > *def.Max {
				return nil, fmt.Errorf("参数 %s 不能大于 %v", def.ID, *def.Max)
			}
			if def.ID == "port" && n == 8080 {
				return nil, fmt.Errorf("VM 端口 8080 已被 Colab 系统保留，请更换端口（如 8000）")
			}
			out[def.ID] = n
		case "bool":
			b := false
			switch v := raw.(type) {
			case bool:
				b = v
			case string:
				b = v == "true" || v == "1"
			case int:
				b = v == 1
			case int64:
				b = v == 1
			case float64:
				b = v == 1
			}
			out[def.ID] = b
		case "select":
			s := fmt.Sprint(raw)
			// GGUF inspection supplies additional choices beyond the manifest presets.
			if manifest.Bundled && manifest.ID == "llama-cpp" && def.ID == "quant" {
				if err := validateLlamaQuant(s, rawInputs); err != nil {
					return nil, err
				}
			} else if len(def.Options) > 0 && !slices.Contains(def.Options, s) {
				return nil, fmt.Errorf("参数 %s 的值 %q 不在可选项中", def.ID, s)
			}
			out[def.ID] = s
		case "hf-model":
			s := strings.TrimSpace(fmt.Sprint(raw))
			if !repoIDRe.MatchString(s) {
				return nil, fmt.Errorf("Hugging Face 仓库名格式错误: %q（需为 owner/name）", s)
			}
			out[def.ID] = s
		default:
			out[def.ID] = fmt.Sprint(raw)
		}
	}
	if manifest.ID == "comfyui" {
		if err := validateComfyInputs(out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func validateLlamaQuant(label string, inputs map[string]any) error {
	if strings.EqualFold(label, "auto") {
		return nil
	}
	if !quant.IsQuantLabel(label) {
		return fmt.Errorf("无法识别 GGUF 量化版本 %q，请重新选择量化版本或使用 auto", label)
	}
	// Direct downloads and Drive sources override the repository filename.
	filename, _ := inputs["filename"].(string)
	modelURL, _ := inputs["model_url"].(string)
	driveSource, _ := inputs["drive_source"].(string)
	if strings.TrimSpace(modelURL) == "" && strings.TrimSpace(driveSource) == "" {
		fileLabel := quant.QuantLabel(strings.TrimSpace(filename))
		if fileLabel != "" && !strings.EqualFold(fileLabel, label) {
			return fmt.Errorf("所选量化版本 %s 与模型文件的 %s 不匹配，请重新选择量化版本", label, fileLabel)
		}
	}
	return nil
}

var commitSHA = regexp.MustCompile(`^[a-fA-F0-9]{40}$`)

func validateComfyInputs(inputs map[string]any) error {
	if revision, ok := inputs["comfy_revision"].(string); ok && !commitSHA.MatchString(revision) {
		return fmt.Errorf("ComfyUI 版本需要完整的 40 位提交 SHA")
	}
	if raw, ok := inputs["custom_nodes_json"].(string); ok {
		var nodes []struct{ Repo, Revision string }
		if json.Unmarshal([]byte(raw), &nodes) != nil || nodes == nil {
			return fmt.Errorf("自定义节点需要 JSON 数组")
		}
		for _, node := range nodes {
			if !strings.HasPrefix(node.Repo, "https://") || !commitSHA.MatchString(node.Revision) {
				return fmt.Errorf("自定义节点需要 HTTPS 仓库和完整的 40 位提交 SHA")
			}
		}
	}
	if raw, ok := inputs["requirements_json"].(string); ok {
		var deps []string
		if json.Unmarshal([]byte(raw), &deps) != nil || deps == nil {
			return fmt.Errorf("额外依赖需要 JSON 字符串数组")
		}
	}
	for _, key := range []string{"workflow_json", "edit_workflow_json"} {
		if raw, ok := inputs[key].(string); ok {
			var workflow map[string]json.RawMessage
			if json.Unmarshal([]byte(raw), &workflow) != nil || len(workflow) == 0 {
				return fmt.Errorf("%s 需要非空 JSON 对象", key)
			}
		}
	}
	return nil
}
