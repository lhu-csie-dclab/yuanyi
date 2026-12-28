# 进程管理、Docker 与 Ray 编排手册 (简体中文)

本文档说明 [`runner.go`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/runner.go)、[`Dockerfile`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/Dockerfile) 与 [`docker-compose.yml`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/docker-compose.yml) 的进程与容器管理机制。

---

## 🧩 文本模型与 `--omni` 模型

两者使用同一个 `vllm-omni` 可执行文件，但参数不同（由 `engine_args.go` 组装）：

| | 文本模型（如 `Qwen3-4B-AWQ`） | 语音／图片／视频／omni 模型 |
| :--- | :--- | :--- |
| 命令 | `vllm-omni serve <model>` | `vllm-omni serve <model> --omni` |
| 显存、TP、dtype、上下文长度 | 取自 `config.json` | 取自各 stage 的 deploy YAML |
| Mooncake KV connector | 有 | 无（omni 的 P/D 分离上游仍属实验性） |

文本模型不能加 `--omni`，vLLM-Omni 0.34.0 会拒绝启动。由 `vllm.omni_mode` 控制，见 [`CONFIG.md`](CONFIG.md)。

镜像以 `vllm/vllm-omni:v0.34.0` 为基础（已含 CUDA 13 版 Mooncake），只额外安装 Ray。使用宿主机模式前请先构建：
`docker build -f Dockerfile.vllm -t vllm-runtime-mooncake:latest .`
