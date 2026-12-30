# Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
# SPDX-License-Identifier: Apache-2.0
#
# Multi-stage build for Yuanyi Client Agent
#
# NOTE: The runtime image is based on the official vLLM-Omni image (vllm/vllm-omni), which
# contains NVIDIA CUDA components subject to NVIDIA's own license terms.

# Stage 0: build the Vue + Vite + Tailwind dashboard. Its dist/ output is
# embedded into the Go binary by web.go's //go:embed directive, so it must
# exist before the Go build runs.
FROM node:22-alpine AS web-builder

WORKDIR /web

COPY web-ui/package.json web-ui/package-lock.jso[n] ./
RUN npm ci

COPY web-ui/ .
RUN npm run build

FROM golang:1.26.6-alpine AS builder


WORKDIR /app

# Copy dependency manifests
COPY go.mod go.su[m] ./
RUN go mod download


# Copy source code
COPY . .

# Bring in the dashboard build from the web-builder stage before compiling,
# since //go:embed web-ui/dist requires the directory to exist at build time.
COPY --from=web-builder /web/dist ./web-ui/dist

# Build static binary
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o client .

# Production image: Combined Runtime (CUDA 13 + vLLM-Omni + Ray + Go Client)
FROM vllm/vllm-omni:v0.34.0

# Only Ray is added: the base image already ships Mooncake for CUDA 13. Do not add Ray's
# "adag" extra, it pulls cupy-cuda12x over the image's cupy-cuda13x.
RUN uv pip install --system --no-cache "ray[default]"

# Adds the loader for the optional 8 GB text-to-video model. The model itself is not included:
# install.sh downloads it only when the user picks it.
COPY fastwan/patch_vllm_omni.py fastwan/umt5_quant.py /tmp/fastwan/
RUN python3 /tmp/fastwan/patch_vllm_omni.py && rm -r /tmp/fastwan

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
