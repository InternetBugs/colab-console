package hf

import (
	"testing"

	"github.com/echohuhu/colab-studio/internal/quant"
	"github.com/echohuhu/colab-studio/internal/types"
)

func TestQwen4ResidentSize(t *testing.T) {
	files := []types.GgufFileEntry{
		{Path: "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00001-of-00002.gguf", Size: 19_360_743_520},
		{Path: "UD-Q3_K_XL/Qwen4-35B-A3B-UD-Q3_K_XL-00002-of-00002.gguf", Size: 11_520_258_240},
	}
	variants, _ := quant.GroupGgufFiles(files)
	total := files[0].Size + files[1].Size
	for mode, expected := range map[string]int64{"on": files[0].Size, "auto": files[0].Size, "off": total} {
		resident := residentVariants(variants, files, mode)
		if len(resident) != 1 || resident[0].Size != expected || variants[0].Size != total {
			t.Fatalf("mode %s: resident %v, download %v", mode, resident, variants)
		}
	}
}
