# 進程管理、Docker 與 Ray 編排手冊

本文件說明 [`runner.go`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/runner.go)、[`Dockerfile`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/Dockerfile) 與 [`docker-compose.yml`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/docker-compose.yml) 的進程與容器管理機制。

---

## 🏃 核心模式

- **Direct Mode（原生容器內模式）**：`ALL_IN_ONE=true` 時，Go Agent 作為 PID 1 原生啟動 `ray` 與 `vllm-omni serve`。
- **Container Mode（宿主機模式）**：透過宿主機 Docker CLI (`docker run`) 啟動服務。

---

## 🧩 文字模型與 `--omni` 模型

兩者使用同一個 `vllm-omni` 執行檔，但參數不同（由 `engine_args.go` 組裝）：

| | 文字模型（如 `Qwen3-4B-AWQ`） | 語音／圖片／影片／omni 模型 |
| :--- | :--- | :--- |
| 指令 | `vllm-omni serve <model>` | `vllm-omni serve <model> --omni` |
| 顯存、TP、dtype、上下文長度 | 取自 `config.json` | 取自各 stage 的 deploy YAML |
| Mooncake KV connector | 有 | 無（omni 的 P/D 分離上游仍屬實驗性） |

文字模型不能加 `--omni`，vLLM-Omni 0.34.0 會拒絕啟動。由 `vllm.omni_mode` 控制，見 [`CONFIG.md`](CONFIG.md)。

映像以 `vllm/vllm-omni:v0.34.0` 為基底（已含 CUDA 13 版 Mooncake），只額外安裝 Ray。使用宿主機模式前請先建置：
`docker build -f Dockerfile.vllm -t vllm-runtime-mooncake:latest .`
