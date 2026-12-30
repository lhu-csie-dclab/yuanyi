// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUseOmniPipeline(t *testing.T) {
	dir := func(name, content string) string {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return d
	}
	text := dir("config.json", `{"model_type":"qwen3"}`)
	omni := dir("config.json", `{"model_type":"qwen3_omni_moe"}`)
	tts := dir("config.json", `{"model_type":"qwen3_tts"}`)
	diffusion := dir("model_index.json", `{"_class_name":"QwenImagePipeline"}`)

	for _, c := range []struct {
		name, mode, dir string
		want, wantErr   bool
	}{
		{"text model", "auto", text, false, false},
		{"unset mode means auto", "", omni, true, false},
		{"tts model", "auto", tts, true, false},
		{"diffusers model", "auto", diffusion, true, false},
		{"missing model", "auto", filepath.Join(text, "nope"), false, false},
		{"forced on", "on", text, true, false},
		{"forced off", "off", omni, false, false},
		{"invalid mode", "yes", text, false, true},
	} {
		got, err := useOmniPipeline(c.mode, c.dir)
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("%s: got %v, err %v", c.name, got, err)
		}
	}
}

func TestBuildServeArgs(t *testing.T) {
	cfg := VLLMConfig{ModelName: "m", Port: 8100, Dtype: "float16", MaxModelLen: 8192, MaxNumSeqs: 32,
		GpuMemoryUtilization: 0.75, TensorParallelSize: 1, KVRole: "kv_both", DeployConfig: "x.yaml"}

	// Identical to the arguments used before the move to vLLM-Omni.
	wantText := []string{"serve", "/data/model", "--served-model-name", "m", "--dtype", "float16",
		"--max-model-len", "8192", "--max-num-seqs", "32", "--gpu-memory-utilization", "0.75",
		"--port", "8100", "--tensor-parallel-size", "1",
		"--kv-transfer-config", `{"kv_connector":"MooncakeConnector","kv_role":"kv_both"}`,
		"--enable-auto-tool-choice", "--enable-prompt-tokens-details", "--tool-call-parser", "hermes"}
	if got := buildServeArgs(cfg, "/data/model", false); !slices.Equal(got, wantText) {
		t.Errorf("text model: got %v", got)
	}
	wantOmni := []string{"serve", "/data/model", "--omni", "--served-model-name", "m", "--port", "8100", "--deploy-config", "x.yaml"}
	if got := buildServeArgs(cfg, "/data/model", true); !slices.Equal(got, wantOmni) {
		t.Errorf("omni model: got %v", got)
	}
}

func TestIsLowMemoryVideoModel(t *testing.T) {
	dir := t.TempDir()
	if isLowMemoryVideoModel(dir) {
		t.Error("a model without the 8-bit text encoder must keep its normal arguments")
	}
	os.Mkdir(filepath.Join(dir, "text_encoder"), 0o755)
	os.WriteFile(filepath.Join(dir, "text_encoder", "umt5_quant.safetensors"), nil, 0o644)
	if !isLowMemoryVideoModel(dir) {
		t.Error("the converted FastWan model must get the low-memory arguments")
	}
}
