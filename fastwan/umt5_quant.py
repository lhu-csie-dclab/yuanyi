# Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
# SPDX-License-Identifier: Apache-2.0
"""Weight-only quantized UMT5 encoder for vLLM-Omni's Wan pipelines.

Linear weights are stored as grouped int4/int8 and the token embedding as int8
rows. Weights are expanded one layer at a time, and all arithmetic runs in
float32, so half-precision overflow cannot occur in the text encoder.
"""
import json
import os

import torch
import torch.nn.functional as F
from safetensors import safe_open
from torch import nn


@torch.no_grad()
def quantize_weight(w: torch.Tensor, bits: int, group: int):
    """Return (codes uint8, scale f16, offset f16 or None) for a 2-D weight."""
    rows, cols = w.shape
    g = w.float().reshape(rows, cols // group, group)
    if bits == 8:
        scale = (g.abs().amax(-1) / 127).clamp_min(1e-7).to(torch.float16)
        q = torch.round(g / scale.float().unsqueeze(-1)).clamp(-127, 127).to(torch.int8)
        return q.reshape(rows, cols).view(torch.uint8), scale, None
    lo, hi = g.amin(-1), g.amax(-1)
    best = None
    for ratio in (1.0, 0.93, 0.86):
        mid, half = (lo + hi) / 2, (hi - lo) / 2 * ratio
        s = (2 * half / 15).clamp_min(1e-7).to(torch.float16)
        o = (mid - half).to(torch.float16)
        q = torch.round((g - o.float().unsqueeze(-1)) / s.float().unsqueeze(-1)).clamp_(0, 15)
        err = (q * s.float().unsqueeze(-1) + o.float().unsqueeze(-1) - g).square().sum(-1)
        if best is None:
            best = [err, q, s, o]
        else:
            m = err < best[0]
            best[0] = torch.where(m, err, best[0])
            best[1] = torch.where(m.unsqueeze(-1), q, best[1])
            best[2] = torch.where(m, s, best[2])
            best[3] = torch.where(m, o, best[3])
    q = best[1].reshape(rows, cols).to(torch.uint8)
    return q[:, 0::2] | (q[:, 1::2] << 4), best[2], best[3]


def expand_weight(codes, scale, offset, bits, group):
    rows = codes.shape[0]
    if bits == 8:
        g = codes.view(torch.int8).to(torch.float32).view(rows, -1, group)
        return (g * scale.float().unsqueeze(-1)).view(rows, -1)
    q = torch.stack((codes & 15, codes >> 4), dim=-1).to(torch.float32).view(rows, -1, group)
    return (q * scale.float().unsqueeze(-1) + offset.float().unsqueeze(-1)).view(rows, -1)


class QuantLinear(nn.Module):
    weight = None  # UMT5's feed-forward inspects ``wo.weight`` before calling it.

    def __init__(self, rows, cols, bits, group):
        super().__init__()
        self.bits, self.group = bits, group
        self.register_buffer("codes", torch.empty(rows, cols * bits // 8, dtype=torch.uint8, device="meta"))
        self.register_buffer("scale", torch.empty(rows, cols // group, dtype=torch.float16, device="meta"))
        off = torch.empty(rows, cols // group, dtype=torch.float16, device="meta") if bits == 4 else None
        self.register_buffer("offset", off)

    def forward(self, x):
        return F.linear(x.float(), expand_weight(self.codes, self.scale, self.offset, self.bits, self.group))


class QuantEmbedding(nn.Module):
    def __init__(self, rows, cols):
        super().__init__()
        self.register_buffer("codes", torch.empty(rows, cols, dtype=torch.uint8, device="meta"))
        self.register_buffer("scale", torch.empty(rows, 1, dtype=torch.float16, device="meta"))

    def forward(self, ids):
        return self.codes[ids].view(torch.int8).float() * self.scale[ids].float()


def build(config, spec):
    from transformers import UMT5EncoderModel

    with torch.device("meta"):
        model = UMT5EncoderModel(config).float()
    for name, mod in list(model.named_modules()):
        if isinstance(mod, nn.Linear):
            bits, group = spec["wo"] if name.endswith(".wo") else spec["linear"]
            parent = model.get_submodule(name.rsplit(".", 1)[0])
            setattr(parent, name.rsplit(".", 1)[1], QuantLinear(mod.out_features, mod.in_features, bits, group))
    emb = QuantEmbedding(config.vocab_size, config.d_model)
    model.shared = emb
    model.encoder.embed_tokens = emb
    return model


def load(model_path, subfolder="text_encoder", **_):
    """Drop-in for ``UMT5EncoderModel.from_pretrained`` on a local quantized folder."""
    from transformers import UMT5Config

    folder = os.path.join(model_path, subfolder)
    with open(os.path.join(folder, "umt5_quant.json")) as f:
        spec = json.load(f)
    model = build(UMT5Config.from_pretrained(folder), spec)
    state = {}
    with safe_open(os.path.join(folder, "umt5_quant.safetensors"), "pt") as f:
        for k in f.keys():
            t = f.get_tensor(k)
            quantized = k.rsplit(".", 1)[1] in ("codes", "scale", "offset")
            state[k] = t if quantized else t.float()
    missing, unexpected = model.load_state_dict(state, strict=False, assign=True)
    missing = [k for k in missing if not k.startswith("encoder.embed_tokens.")]
    if missing or unexpected:
        raise RuntimeError(f"UMT5 quantized checkpoint mismatch: missing={missing[:5]} unexpected={unexpected[:5]}")
    model.encoder.embed_tokens = model.shared
    left = [n for n, t in (*model.named_parameters(), *model.named_buffers()) if t.is_meta]
    if left:
        raise RuntimeError(f"UMT5 tensors left without data: {left[:5]}")
    return model.eval().requires_grad_(False)
