// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
//
// vLLM-Omni 啟動參數組裝 (僅 Linux/Docker 路徑使用；Windows 原生路徑仍走 vllm-windows)。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// vllmOmniBinary 與 rayBinary 刻意不寫絕對路徑，由映像的 PATH 解析。
	vllmOmniBinary = "vllm-omni"
	rayBinary      = "ray"
)

// useOmniPipeline 決定是否以 `--omni` 啟動多階段/擴散引擎。
//
// 不能一律加上 --omni：模型沒有註冊 omni pipeline 時 (例如 Qwen3-4B-AWQ)，vLLM-Omni 會以
// "did not resolve to a registered Omni pipeline" 拒絕啟動。純文字模型要用同一個 vllm-omni
// 執行檔但不帶 --omni。
//
// auto 只看模型目錄中的特徵檔：model_index.json (diffusers 模型)，或 config.json 的
// model_type 含有 omni/tts。其他 omni 模型 (例如 bagel) 請明確設定 omni_mode: "on"。
func useOmniPipeline(mode, modelDir string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "on":
		return true, nil
	case "off":
		return false, nil
	case "", "auto":
	default:
		return false, fmt.Errorf("vllm.omni_mode 必須是 auto、on 或 off，目前是 %q", mode)
	}

	if _, err := os.Stat(filepath.Join(modelDir, "model_index.json")); err == nil {
		return true, nil
	}
	data, err := os.ReadFile(filepath.Join(modelDir, "config.json"))
	if err != nil {
		return false, nil // 讀不到就當一般文字模型，由引擎自己回報真正的載入錯誤
	}
	var hf struct {
		ModelType string `json:"model_type"`
	}
	if json.Unmarshal(data, &hf) != nil {
		return false, nil
	}
	modelType := strings.ToLower(hf.ModelType)
	return strings.Contains(modelType, "omni") || strings.Contains(modelType, "tts"), nil
}

// isLowMemoryVideoModel 判斷模型是否為 fastwan/build_model.py 產生的 8 GB 顯卡影片模型。
// 依檔案判斷而不另設選項，切換模型時就不必同時改設定檔。
func isLowMemoryVideoModel(modelDir string) bool {
	_, err := os.Stat(filepath.Join(modelDir, "text_encoder", "umt5_quant.safetensors"))
	return err == nil
}

// lowMemoryVideoArgs 讓文字編碼器與影片模型輪流使用顯存，並分塊解碼影片。
// 這組參數與環境變數在 8 GB 顯卡上實測過 (832x480、5 秒，顯存最高約 6.4 GB)。
var lowMemoryVideoArgs = []string{
	"--dtype", "float16",
	"--enforce-eager",
	"--vae-use-tiling",
	"--diffusion-offload-config", `{"mode":"module","components":["dit","text_encoder"]}`,
}

var lowMemoryVideoEnv = []string{
	"PYTORCH_CUDA_ALLOC_CONF=expandable_segments:True",
	"VLLM_WORKER_MULTIPROC_METHOD=spawn",
	"HF_HUB_OFFLINE=1", // 模型檔案都在本機
}

// buildServeArgs 組出 `vllm-omni` 之後的參數，Docker 與 All-in-One 兩種模式共用。
// 文字模型的參數與改用 vLLM-Omni 之前完全相同。
func buildServeArgs(cfg VLLMConfig, modelPath string, omni bool) []string {
	if omni {
		// 顯存、並行度、dtype 等由每個 stage 的 deploy YAML 決定。若把單引擎的數值傳進去，
		// 會套用到所有 stage (例如每個 stage 都要 90% 顯存)。Omni 的 P/D 分離上游仍屬實驗性，
		// 因此也不帶 Mooncake 的 --kv-transfer-config。
		args := []string{"serve", modelPath, "--omni",
			"--served-model-name", cfg.ModelName,
			"--port", fmt.Sprintf("%d", cfg.Port),
		}
		if cfg.DeployConfig != "" {
			args = append(args, "--deploy-config", cfg.DeployConfig)
		}
		return args
	}

	return []string{"serve", modelPath,
		"--served-model-name", cfg.ModelName,
		"--dtype", cfg.Dtype,
		"--max-model-len", fmt.Sprintf("%d", cfg.MaxModelLen),
		"--max-num-seqs", fmt.Sprintf("%d", cfg.MaxNumSeqs),
		"--gpu-memory-utilization", fmt.Sprintf("%.2f", cfg.GpuMemoryUtilization),
		"--port", fmt.Sprintf("%d", cfg.Port),
		"--tensor-parallel-size", fmt.Sprintf("%d", cfg.TensorParallelSize),
		"--kv-transfer-config", fmt.Sprintf(`{"kv_connector":"MooncakeConnector","kv_role":"%s"}`, cfg.KVRole),
		"--enable-auto-tool-choice",
		"--enable-prompt-tokens-details",
		"--tool-call-parser", "hermes",
	}
}
