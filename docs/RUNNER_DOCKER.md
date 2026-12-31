# Process Management, Docker, & Ray Orchestration Guide

This document details process and container orchestration implemented in [`runner.go`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/runner.go), [`Dockerfile`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/Dockerfile), and [`docker-compose.yml`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/docker-compose.yml).

---

## 🏃 Process Management (`runner.go`)

`Runner` manages the lifecycle of the Ray Head cluster and vLLM-Omni inference engine processes.

### Execution Modes

1. **Direct Mode (Native All-in-One Container)**:
   - Triggered when `ALL_IN_ONE=true`, `DIRECT_MODE=true`, or `vllm-omni` is on `PATH` and there is no Docker socket.
   - Go agent acts as **PID 1**, natively executing Ray and vLLM-Omni commands via `os/exec`.
2. **Container Mode (Host Docker CLI)**:
   - Triggered on host systems without pre-baked vLLM-Omni environments.
   - Launches containers via `docker run -d` and `docker exec`.

### Text models and `--omni` models

Both kinds run on the same `vllm-omni` executable, but not with the same arguments
(`engine_args.go`):

| | Text model (e.g. `Qwen3-4B-AWQ`) | Speech / image / video / omni model |
| :--- | :--- | :--- |
| Command | `vllm-omni serve <model>` | `vllm-omni serve <model> --omni` |
| VRAM, TP, dtype, context length | From `config.json` | From the per-stage deploy YAML |
| Mooncake KV connector | Yes (`--kv-transfer-config`) | No, P/D split for omni pipelines is still experimental upstream |

`--omni` cannot be used for text models: vLLM-Omni 0.34.0 rejects them with "did not resolve to
a registered Omni pipeline". `vllm.omni_mode` controls the choice, see [`CONFIG.md`](CONFIG.md).

For Container Mode, build the engine image first:
`docker build -f Dockerfile.vllm -t vllm-runtime-mooncake:latest .`

---

## 🛠️ Docker Container Build (`Dockerfile`)

The project uses a 3-stage Docker build. `web.go` embeds the dashboard's compiled
assets via `//go:embed web-ui/dist`, so the Vue frontend must be built into
`web-ui/dist` *before* the Go build runs — hence the dedicated `web-builder` stage:

```dockerfile
# Stage 0: build the Vue + Vite + Tailwind dashboard
FROM node:22-alpine AS web-builder
WORKDIR /web
COPY web-ui/package.json web-ui/package-lock.jso[n] ./
RUN npm ci
COPY web-ui/ .
RUN npm run build

# Stage 1: Build static Go agent binary
FROM golang:1.26-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# //go:embed web-ui/dist requires the directory to exist at build time
COPY --from=web-builder /web/dist ./web-ui/dist
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o client .

# Stage 2: Combined Runtime (CUDA 13 + vLLM-Omni + Ray + Go Client)
FROM vllm/vllm-omni:v0.34.0

# Only Ray is added: the base image already ships Mooncake for CUDA 13. Do not add Ray's
# "adag" extra, it pulls cupy-cuda12x over the image's cupy-cuda13x.
RUN uv pip install --system --no-cache "ray[default]"

# The base image runs as root. docker-compose.yml drops every capability, and root without
# CAP_DAC_OVERRIDE cannot write the bind-mounted config.json owned by the host user, so run
# as uid 1000 like the previous runtime image did.
RUN getent passwd 1000 >/dev/null || useradd --uid 1000 --create-home yuanyi
RUN mkdir -p /home/yuanyi && chown 1000 /home/yuanyi /app
ENV HOME=/home/yuanyi

WORKDIR /app

# Copy static Go client executable from builder
COPY --from=builder /app/client /app/client

USER 1000

EXPOSE 50007 50006 8100 8998

# Go agent acts as PID 1 native orchestrator for Ray and vLLM-Omni
ENTRYPOINT ["/app/client"]
```

---

## 🐳 Docker Compose Stack (`docker-compose.yml`)

```yaml
version: '3.8'

services:
  yuanyi-client:
    build:
      context: .
      dockerfile: Dockerfile
    container_name: yuanyi_client_node
    network_mode: "host"
    ipc: "host"
    shm_size: "16gb"
    environment:
      - ALL_IN_ONE=true
      - DIRECT_MODE=true
      - NCCL_SOCKET_IFNAME=${IFACE:-eth0}
      - GLOO_SOCKET_IFNAME=${IFACE:-eth0}
    volumes:
      - ./config.json:/app/config.json
      - ${ABS_MODEL_PATH}:/data/model
      - ./mooncake.json:/data/mooncake.json
    deploy:
      resources:
        reservations:
          devices:
            - driver: nvidia
              count: all
              capabilities: [gpu]
    restart: unless-stopped
```

### Critical Container Settings
- `network_mode: "host"`: Binds container ports directly to host network interface.
- `ipc: "host"` & `shm_size: "16gb"`: Required for zero-copy GPU shared memory and multi-GPU NCCL inter-process communication.
- `reservations.devices`: Passes host NVIDIA GPUs into the container via NVIDIA Container Toolkit.
