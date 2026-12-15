package quant

import (
	"encoding/binary"
	"fmt"
	"math"
	"path"
	"sort"
	"strings"

	"github.com/echohuhu/colab-studio/internal/types"
)

const (
	ReserveMib             = 1024.0
	ComputeMib             = 512.0
	ComputeFraction        = 0.05
	BudgetFraction         = 0.97
	FallbackKvBytesPerTok  = 128 * 1024
	FallbackCtx            = 32768
	MinAutoCtx             = 8192
)

var KvFactor = map[string]float64{
	"f16":  1.0,
	"q8_0": 34.0 / 64.0,
	"q4_0": 18.0 / 64.0,
}

var FullPrecision = map[string]bool{
	"F16":  true,
	"BF16": true,
	"F32":  true,
}

var lowBitPrefixes = []string{"Q3", "Q2", "Q1", "IQ3", "IQ2", "IQ1", "TQ"}

type GPUProfile struct {
	GPULabel    string
	Accelerator types.Accelerator
	VramMib     int
}

var ColabGPUProfiles = []GPUProfile{
	{GPULabel: "T4 · 15 GB", Accelerator: types.AcceleratorT4, VramMib: 15360},
	{GPULabel: "L4 · 22.5 GB", Accelerator: types.AcceleratorL4, VramMib: 23034},
	{GPULabel: "A100 · 40 GB", Accelerator: types.AcceleratorA100, VramMib: 40960},
	{GPULabel: "A100 · 80 GB", Accelerator: types.AcceleratorA100, VramMib: 81920},
}

func isASCIIAlnumOrUnderscore(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		if !isUpper && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func IsQuantToken(token string) bool {
	u := strings.ToUpper(token)
	if !isASCIIAlnumOrUnderscore(u) {
		return false
	}
	if u == "F16" || u == "F32" || u == "BF16" || strings.HasPrefix(u, "MXFP4") {
		return true
	}
	for _, prefix := range []string{"IQ", "TQ", "Q"} {
		if strings.HasPrefix(u, prefix) {
			rest := u[len(prefix):]
			return len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9'
		}
	}
	return false
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func StripShardSuffix(stem string) string {
	if len(stem) >= 15 {
		tail := stem[len(stem)-15:]
		if tail[0] == '-' && allDigits(tail[1:6]) && tail[6:10] == "-of-" && allDigits(tail[10:15]) {
			return stem[:len(stem)-15]
		}
	}
	return stem
}

func IsShardFile(filePath string) bool {
	base := strings.ToLower(path.Base(filePath))
	if !strings.HasSuffix(base, ".gguf") {
		return false
	}
	stem := base[:len(base)-5]
	if len(stem) < 15 {
		return false
	}
	tail := stem[len(stem)-15:]
	return tail[0] == '-' && allDigits(tail[1:6]) && tail[6:10] == "-of-" && allDigits(tail[10:15])
}

func IsDraftFile(filePath string) bool {
	base := strings.ToLower(path.Base(filePath))
	return strings.HasPrefix(base, "draft-") ||
		strings.Contains(base, "-draft-") ||
		strings.Contains(base, "_draft_") ||
		strings.Contains(base, ".draft.")
}

func QuantLabel(filePath string) string {
	base := path.Base(filePath)
	if !strings.HasSuffix(strings.ToLower(base), ".gguf") {
		return ""
	}
	stem := StripShardSuffix(base[:len(base)-5])
	tokens := strings.FieldsFunc(stem, func(r rune) bool {
		return r == '-' || r == '.'
	})
	hasNoMtp := false
	for _, t := range tokens {
		if strings.EqualFold(t, "nomtp") {
			hasNoMtp = true
			break
		}
	}
	for i := len(tokens) - 1; i >= 0; i-- {
		if IsQuantToken(tokens[i]) {
			label := strings.ToUpper(tokens[i])
			if i > 0 && strings.EqualFold(tokens[i-1], "ud") {
				label = "UD-" + label
			}
			if hasNoMtp {
				return "NOMTP-" + label
			}
			return label
		}
	}
	return ""
}

func IsMmproj(filePath string) bool {
	return strings.Contains(strings.ToLower(path.Base(filePath)), "mmproj")
}

func GroupGgufFiles(files []types.GgufFileEntry) ([]types.GgufVariant, []types.GgufFileEntry) {
	byLabel := make(map[string]*types.GgufVariant)
	mmprojFiles := make([]types.GgufFileEntry, 0)

	for _, entry := range files {
		if !strings.HasSuffix(strings.ToLower(entry.Path), ".gguf") {
			continue
		}
		if IsMmproj(entry.Path) {
			mmprojFiles = append(mmprojFiles, entry)
			continue
		}
		if IsDraftFile(entry.Path) {
			continue
		}
		label := QuantLabel(entry.Path)
		if label == "" {
			continue
		}
		if existing, ok := byLabel[label]; ok {
			if IsShardFile(entry.Path) || IsShardFile(existing.Files[0]) {
				existing.Files = append(existing.Files, entry.Path)
				existing.Size += entry.Size
			} else if entry.Size > existing.Size {
				existing.Files = []string{entry.Path}
				existing.Size = entry.Size
			}
		} else {
			byLabel[label] = &types.GgufVariant{
				Quant: label,
				Files: []string{entry.Path},
				Size:  entry.Size,
			}
		}
	}

	variants := make([]types.GgufVariant, 0, len(byLabel))
	for _, v := range byLabel {
		sort.Strings(v.Files)
		variants = append(variants, *v)
	}
	sort.Slice(variants, func(i, j int) bool {
		if variants[i].Size != variants[j].Size {
			return variants[i].Size > variants[j].Size
		}
		return variants[i].Quant < variants[j].Quant
	})
	sort.Slice(mmprojFiles, func(i, j int) bool {
		return mmprojFiles[i].Path < mmprojFiles[j].Path
	})
	return variants, mmprojFiles
}

func PickMmproj(mmprojFiles []types.GgufFileEntry, preference string) *types.GgufFileEntry {
	if preference == "" {
		preference = "auto"
	}
	if preference == "none" || len(mmprojFiles) == 0 {
		return nil
	}
	candidates := make([]types.GgufFileEntry, 0, len(mmprojFiles))
	if preference != "auto" {
		q := strings.ToLower(preference)
		for _, f := range mmprojFiles {
			if strings.Contains(strings.ToLower(f.Path), q) {
				candidates = append(candidates, f)
			}
		}
		if len(candidates) == 0 {
			return nil
		}
	} else {
		candidates = append(candidates, mmprojFiles...)
	}

	score := func(p string) int {
		lower := strings.ToLower(p)
		if strings.Contains(lower, "-f16") || strings.Contains(lower, "_f16") {
			return 0
		}
		if strings.Contains(lower, "bf16") {
			return 1
		}
		return 2
	}
	sort.Slice(candidates, func(i, j int) bool {
		si, sj := score(candidates[i].Path), score(candidates[j].Path)
		if si != sj {
			return si < sj
		}
		return candidates[i].Path < candidates[j].Path
	})
	chosen := candidates[0]
	return &chosen
}

func baseQuantToken(label string) string {
	label = strings.TrimPrefix(strings.ToUpper(label), "NOMTP-")
	return strings.TrimPrefix(label, "UD-")
}

func IsQuantLabel(label string) bool {
	return IsQuantToken(baseQuantToken(label))
}

func IsLowBitVariant(v types.GgufVariant) bool {
	q := baseQuantToken(v.Quant)
	for _, prefix := range lowBitPrefixes {
		if strings.HasPrefix(q, prefix) {
			return true
		}
	}
	return false
}

func EstimateMib(weightsBytes int64, mmprojBytes int64, kvBytesPerToken int64, ctx int, kv string) float64 {
	const mib = 1024.0 * 1024.0
	w := float64(weightsBytes) / mib
	factor := KvFactor[kv]
	if factor == 0 {
		factor = 1.0
	}
	return w +
		float64(mmprojBytes)/mib +
		(float64(kvBytesPerToken)*factor*float64(ctx))/mib +
		ReserveMib +
		ComputeMib +
		ComputeFraction*w
}

func BuildCtxLadder(requestedCtx int, modelCtx int) (ladder []int, maxCtx int) {
	if requestedCtx > 0 {
		return []int{requestedCtx}, requestedCtx
	}
	if modelCtx > 0 {
		maxCtx = modelCtx
	} else {
		maxCtx = FallbackCtx
	}
	ladder = []int{maxCtx}
	c := maxCtx
	for c/2 >= MinAutoCtx {
		c = c / 2
		ladder = append(ladder, c)
	}
	return ladder, maxCtx
}

type FitInput struct {
	VramMib         int
	Ctx             int
	ModelCtx        int
	KvBytesPerToken int64
	MmprojBytes     int64
	Kv              string // "", "f16", "q8_0", "q4_0"
}

func tryFit(variant types.GgufVariant, input FitInput, ctx int, maxCtx int) *types.QuantFitResult {
	kvb := input.KvBytesPerToken
	if kvb <= 0 {
		kvb = FallbackKvBytesPerTok
	}
	budget := float64(input.VramMib) * BudgetFraction
	kvCandidates := []string{"f16", "q8_0"}
	if input.Kv != "" {
		kvCandidates = []string{input.Kv}
	}

	for _, kv := range kvCandidates {
		est := EstimateMib(variant.Size, input.MmprojBytes, kvb, ctx, kv)
		if est <= budget {
			ctxReduced := ctx < maxCtx
			kvReduced := input.Kv == "" && kv != "f16"
			reasons := []string{
				fmt.Sprintf("约 %d / %d MiB", int(math.Ceil(est)), int(math.Floor(budget))),
			}
			if kvReduced {
				reasons = append(reasons, fmt.Sprintf("KV 缓存降至 %s", kv))
			}
			if ctxReduced {
				reasons = append(reasons, fmt.Sprintf("上下文缩减至 %d", ctx))
			}
			if input.KvBytesPerToken <= 0 {
				reasons = append(reasons, "按保守 KV 开销估算")
			}
			filesCopy := make([]string, len(variant.Files))
			copy(filesCopy, variant.Files)
			return &types.QuantFitResult{
				Quant:       variant.Quant,
				Kv:          kv,
				Ctx:         ctx,
				EstimateMib: int(math.Ceil(est)),
				BudgetMib:   int(math.Floor(budget)),
				CtxReduced:  ctxReduced,
				KvReduced:   kvReduced,
				Files:       filesCopy,
				Reason:      strings.Join(reasons, "；"),
			}
		}
	}
	return nil
}

func FitAuto(variants []types.GgufVariant, input FitInput) *types.QuantFitResult {
	quantised := make([]types.GgufVariant, 0, len(variants))
	for _, v := range variants {
		if !FullPrecision[v.Quant] {
			quantised = append(quantised, v)
		}
	}
	pool := quantised
	if len(pool) == 0 {
		pool = variants
	}
	normal := make([]types.GgufVariant, 0, len(pool))
	for _, v := range pool {
		if !IsLowBitVariant(v) {
			normal = append(normal, v)
		}
	}
	ladder, maxCtx := BuildCtxLadder(input.Ctx, input.ModelCtx)

	for _, tier := range [][]types.GgufVariant{normal, pool} {
		for _, ctx := range ladder {
			for _, variant := range tier {
				if fit := tryFit(variant, input, ctx, maxCtx); fit != nil {
					return fit
				}
			}
		}
	}
	return nil
}

func FitFixed(variants []types.GgufVariant, quant string, input FitInput) (fit *types.QuantFitResult, fittingQuants []string, found bool) {
	var target *types.GgufVariant
	for i := range variants {
		if strings.EqualFold(variants[i].Quant, quant) {
			target = &variants[i]
			break
		}
	}
	if target == nil {
		return nil, nil, false
	}
	ladder, maxCtx := BuildCtxLadder(input.Ctx, input.ModelCtx)
	for _, ctx := range ladder {
		if f := tryFit(*target, input, ctx, maxCtx); f != nil {
			return f, nil, true
		}
	}
	fittingQuants = make([]string, 0)
	for _, w := range variants {
		for _, c := range ladder {
			if tryFit(w, input, c, maxCtx) != nil {
				fittingQuants = append(fittingQuants, w.Quant)
				break
			}
		}
	}
	return nil, fittingQuants, true
}

func EstimateMatrixForGpus(
	variants []types.GgufVariant,
	metadata types.GgufMetadata,
	quant string,
	ctx int,
	kv string,
	mmprojBytes int64,
) []types.GpuFitEstimate {
	if quant == "" {
		quant = "auto"
	}
	modelCtx := 0
	if metadata.ContextLength != nil {
		modelCtx = *metadata.ContextLength
	}
	var kvb int64
	if metadata.KvBytesPerToken != nil {
		kvb = *metadata.KvBytesPerToken
	}

	out := make([]types.GpuFitEstimate, 0, len(ColabGPUProfiles))
	for _, profile := range ColabGPUProfiles {
		input := FitInput{
			VramMib:         profile.VramMib,
			Ctx:             ctx,
			ModelCtx:        modelCtx,
			KvBytesPerToken: kvb,
			MmprojBytes:     mmprojBytes,
			Kv:              kv,
		}
		if strings.EqualFold(quant, "auto") {
			fit := FitAuto(variants, input)
			errMsg := ""
			if fit == nil {
				errMsg = fmt.Sprintf("显存不足（%d MiB）", profile.VramMib)
			}
			out = append(out, types.GpuFitEstimate{
				GpuLabel:    profile.GPULabel,
				Accelerator: profile.Accelerator,
				VramMib:     profile.VramMib,
				Fit:         fit,
				Error:       errMsg,
			})
			continue
		}
		fit, fittingQuants, found := FitFixed(variants, quant, input)
		errMsg := ""
		if fit == nil {
			if !found {
				errMsg = fmt.Sprintf("仓库无 %s 文件", quant)
			} else if len(fittingQuants) > 0 {
				errMsg = fmt.Sprintf("%s 超出显存；可放得下：%s", quant, strings.Join(fittingQuants, ", "))
			} else {
				errMsg = fmt.Sprintf("即使降级也无法放入 %d MiB", profile.VramMib)
			}
		}
		out = append(out, types.GpuFitEstimate{
			GpuLabel:    profile.GPULabel,
			Accelerator: profile.Accelerator,
			VramMib:     profile.VramMib,
			Fit:         fit,
			Error:       errMsg,
		})
	}
	return out
}

// ------------------------------------------------------------------ Binary GGUF header parser

var ggufScalarSizes = map[uint32]int{
	0:  1,
	1:  1,
	2:  2,
	3:  2,
	4:  4,
	5:  4,
	6:  4,
	7:  1,
	10: 8,
	11: 8,
	12: 8,
}

type ggufReader struct {
	b   []byte
	pos int
}

func (r *ggufReader) ensure(n int) bool {
	return n >= 0 && r.pos+n <= len(r.b)
}

func (r *ggufReader) readU8() (uint8, bool) {
	if !r.ensure(1) {
		return 0, false
	}
	v := r.b[r.pos]
	r.pos++
	return v, true
}

func (r *ggufReader) readI8() (int8, bool) {
	u, ok := r.readU8()
	return int8(u), ok
}

func (r *ggufReader) readU16() (uint16, bool) {
	if !r.ensure(2) {
		return 0, false
	}
	v := binary.LittleEndian.Uint16(r.b[r.pos:])
	r.pos += 2
	return v, true
}

func (r *ggufReader) readI16() (int16, bool) {
	u, ok := r.readU16()
	return int16(u), ok
}

func (r *ggufReader) readU32() (uint32, bool) {
	if !r.ensure(4) {
		return 0, false
	}
	v := binary.LittleEndian.Uint32(r.b[r.pos:])
	r.pos += 4
	return v, true
}

func (r *ggufReader) readI32() (int32, bool) {
	u, ok := r.readU32()
	return int32(u), ok
}

func (r *ggufReader) readF32() (float32, bool) {
	u, ok := r.readU32()
	if !ok {
		return 0, false
	}
	return math.Float32frombits(u), true
}

func (r *ggufReader) readU64() (uint64, bool) {
	if !r.ensure(8) {
		return 0, false
	}
	v := binary.LittleEndian.Uint64(r.b[r.pos:])
	r.pos += 8
	return v, true
}

func (r *ggufReader) readI64() (int64, bool) {
	u, ok := r.readU64()
	return int64(u), ok
}

func (r *ggufReader) readF64() (float64, bool) {
	u, ok := r.readU64()
	if !ok {
		return 0, false
	}
	return math.Float64frombits(u), true
}

func (r *ggufReader) readString() (string, bool) {
	n, ok := r.readU64()
	if !ok || n > 16*1024*1024 {
		return "", false
	}
	if !r.ensure(int(n)) {
		return "", false
	}
	s := string(r.b[r.pos : r.pos+int(n)])
	r.pos += int(n)
	return s, true
}

func (r *ggufReader) readScalar(t uint32) (any, bool) {
	switch t {
	case 0:
		return r.readU8()
	case 1:
		return r.readI8()
	case 2:
		return r.readU16()
	case 3:
		return r.readI16()
	case 4:
		return r.readU32()
	case 5:
		return r.readI32()
	case 6:
		return r.readF32()
	case 7:
		v, ok := r.readU8()
		return v != 0, ok
	case 10:
		return r.readU64()
	case 11:
		return r.readI64()
	case 12:
		return r.readF64()
	default:
		return nil, false
	}
}

func (r *ggufReader) readValue(t uint32) (any, bool) {
	if _, isScalar := ggufScalarSizes[t]; isScalar {
		return r.readScalar(t)
	}
	if t == 8 {
		return r.readString()
	}
	if t == 9 {
		elemType, ok := r.readU32()
		if !ok {
			return nil, false
		}
		count, ok := r.readU64()
		if !ok {
			return nil, false
		}
		if elemType == 8 {
			if count > 1_000_000 {
				return nil, false
			}
			for i := uint64(0); i < count; i++ {
				if _, ok := r.readString(); !ok {
					return nil, false
				}
			}
			return nil, true
		}
		if elemSize, isScalar := ggufScalarSizes[elemType]; isScalar {
			if count <= 4096 {
				out := make([]any, 0, count)
				for i := uint64(0); i < count; i++ {
					v, ok := r.readScalar(elemType)
					if !ok {
						return nil, false
					}
					out = append(out, v)
				}
				return out, true
			}
			byteCount := count * uint64(elemSize)
			if byteCount > uint64(len(r.b)-r.pos) {
				return nil, false
			}
			r.pos += int(byteCount)
			return nil, true
		}
		return nil, false
	}
	return nil, false
}

func ParseGgufMetadata(data []byte) map[string]any {
	meta := make(map[string]any)
	r := &ggufReader{b: data}
	if !r.ensure(4) || string(r.b[:4]) != "GGUF" {
		return meta
	}
	r.pos = 4
	version, ok := r.readU32()
	if !ok || version < 2 {
		return meta
	}
	if _, ok := r.readU64(); !ok {
		return meta
	}
	kvCount, ok := r.readU64()
	if !ok {
		return meta
	}
	for i := uint64(0); i < kvCount; i++ {
		key, ok := r.readString()
		if !ok {
			return meta
		}
		valType, ok := r.readU32()
		if !ok {
			return meta
		}
		val, ok := r.readValue(valType)
		if !ok {
			return meta
		}
		meta[key] = val
	}
	return meta
}

func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case uint8:
		return int64(x), true
	case int8:
		return int64(x), true
	case uint16:
		return int64(x), true
	case int16:
		return int64(x), true
	case uint32:
		return int64(x), true
	case int32:
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return 0, false
		}
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float32:
		return int64(x), true
	case float64:
		return int64(x), true
	default:
		return 0, false
	}
}

func ExtractGgufMetadata(meta map[string]any) types.GgufMetadata {
	hasMtp := false
	for k := range meta {
		if strings.Contains(k, "nextn_predict_layers") || strings.Contains(k, "mtp_num_hidden_layers") {
			hasMtp = true
			break
		}
	}
	arch, ok := meta["general.architecture"].(string)
	if !ok || arch == "" {
		return types.GgufMetadata{HasMtp: hasMtp, Raw: meta}
	}

	g := func(name string) any { return meta[arch+"."+name] }

	var ctxPtr *int
	if c, ok := toInt64(g("context_length")); ok {
		ci := int(c)
		ctxPtr = &ci
	}

	blocks, hasBlocks := toInt64(g("block_count"))
	rawHeads := g("attention.head_count")
	var heads int64
	var hasHeads bool
	if arr, isArr := rawHeads.([]any); isArr {
		for _, item := range arr {
			if n, ok := toInt64(item); ok && (!hasHeads || n > heads) {
				heads = n
				hasHeads = true
			}
		}
	} else if n, ok := toInt64(rawHeads); ok {
		heads = n
		hasHeads = true
	}

	embd, hasEmbd := toInt64(g("embedding_length"))
	keyLen, hasKeyLen := toInt64(g("attention.key_length"))
	if !hasKeyLen && hasEmbd && hasHeads && heads > 0 {
		keyLen = embd / heads
		hasKeyLen = true
	}
	valLen, hasValLen := toInt64(g("attention.value_length"))
	if !hasValLen && hasKeyLen {
		valLen = keyLen
		hasValLen = true
	}

	if !hasBlocks || blocks <= 0 || !hasKeyLen || !hasValLen {
		return types.GgufMetadata{
			Architecture:  arch,
			ContextLength: ctxPtr,
			HasMtp:        hasMtp,
			Raw:           meta,
		}
	}

	kvHeadsRaw := g("attention.head_count_kv")
	if arr, isArr := kvHeadsRaw.([]any); isArr {
		var sum int64
		for _, v := range arr {
			if n, ok := toInt64(v); ok {
				sum += n
			}
		}
		kvb := sum * (keyLen + valLen) * 2
		return types.GgufMetadata{
			Architecture:    arch,
			ContextLength:   ctxPtr,
			KvBytesPerToken: &kvb,
			HasMtp:          hasMtp,
			Raw:             meta,
		}
	}

	var kvHeads int64
	var hasKvHeads bool
	if n, ok := toInt64(kvHeadsRaw); ok {
		kvHeads = n
		hasKvHeads = true
	} else if hasHeads {
		kvHeads = heads
		hasKvHeads = true
	}
	if !hasKvHeads || kvHeads <= 0 {
		return types.GgufMetadata{
			Architecture:  arch,
			ContextLength: ctxPtr,
			HasMtp:        hasMtp,
			Raw:           meta,
		}
	}

	layers := blocks
	if interval, ok := toInt64(g("full_attention_interval")); ok && interval > 0 {
		layers = blocks / interval
	}

	kvb := layers * kvHeads * (keyLen + valLen) * 2
	return types.GgufMetadata{
		Architecture:    arch,
		ContextLength:   ctxPtr,
		KvBytesPerToken: &kvb,
		HasMtp:          hasMtp,
		Raw:             meta,
	}
}
