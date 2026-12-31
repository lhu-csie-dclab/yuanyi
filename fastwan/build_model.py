# Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
# SPDX-License-Identifier: Apache-2.0
"""Build the 8 GB FastWan folder straight from Hugging Face, without a cache copy.

Every source file is streamed once, converted a few rows at a time and written
into the output file; its SHA-256 is compared with the published one.
Parts that already finished are skipped, so an interrupted build can simply be run again.
usage: python3 build_model.py --out DIR [--only te|dit|vae|small] [--source LOCAL_COPY]
"""
import argparse, hashlib, json, os, struct, sys, time, urllib.error, urllib.request
from concurrent.futures import ThreadPoolExecutor

import torch

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from umt5_quant import quantize_weight

REPO = "FastVideo/FastWan-QAD-FP8-1.3B"
REV = "3de0eec0e2562923d38a87344127a86a35a3c11d"
BASE = f"https://huggingface.co/{REPO}/resolve/{REV}/"
SMALL = ["scheduler/scheduler_config.json", "text_encoder/config.json", "tokenizer/special_tokens_map.json",
         "tokenizer/spiece.model", "tokenizer/tokenizer.json", "tokenizer/tokenizer_config.json",
         "transformer/config.json", "vae/config.json", "model_index.json"]
SHARDS = [f"text_encoder/model-0000{i}-of-00005.safetensors" for i in range(1, 6)]
SHA = json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "source_sha256.json")))
SPEC = {"linear": [8, 64], "wo": [8, 64]}
ST = {torch.float16: "F16", torch.uint8: "U8"}


class Source:
    """Sequential reader with resume that hashes everything it reads."""

    def __init__(self, name, local):
        self.name, self.local, self.pos, self.h, self.r = name, local, 0, hashlib.sha256(), None

    def _open(self):
        if self.local:
            f = open(os.path.join(self.local, self.name), "rb")
            f.seek(self.pos)
            return f
        req = urllib.request.Request(BASE + self.name, headers={"Range": f"bytes={self.pos}-", "User-Agent": "python-urllib"})
        r = urllib.request.urlopen(req, timeout=60)
        if self.pos and r.status != 206:
            raise OSError("server ignored the range request")
        return r

    def read(self, n):
        out, got, tries = bytearray(n), 0, 0
        view = memoryview(out)
        while got < n:
            try:
                if self.r is None:
                    self.r = self._open()
                k = self.r.readinto(view[got:got + (1 << 22)])
                if not k:
                    raise OSError("connection closed early")
                self.h.update(view[got:got + k])
                got += k
                self.pos += k
                tries = 0
            except (OSError, urllib.error.URLError) as e:
                self.r = None
                tries += 1
                if tries > 12:
                    raise
                print(f"  retry {tries} {self.name}: {e}", flush=True)
                time.sleep(min(60, 5 * tries))
        return out

    def header(self):
        n = struct.unpack("<Q", self.read(8))[0]
        h = json.loads(self.read(n))
        h.pop("__metadata__", None)
        return sorted(h.items(), key=lambda kv: kv[1]["data_offsets"][0])

    def finish(self):
        if self.h.hexdigest() != SHA[self.name]:
            raise SystemExit(f"SHA-256 mismatch: {self.name}")
        print(f"  verified {self.name}", flush=True)


class Writer:
    def __init__(self, path, entries):
        head, off = {}, 0
        for name, dtype, shape in entries:
            size = torch.empty(0, dtype=dtype).element_size()
            for d in shape:
                size *= d
            head[name] = {"dtype": ST[dtype], "shape": list(shape), "data_offsets": [off, off + size]}
            off += size
        raw = json.dumps(head).encode()
        raw += b" " * (-len(raw) % 8)
        self.base, self.head, self.path = 8 + len(raw), head, path
        self.fd = os.open(path + ".part", os.O_RDWR | os.O_CREAT | os.O_TRUNC)
        os.pwrite(self.fd, struct.pack("<Q", len(raw)) + raw, 0)
        os.posix_fallocate(self.fd, 0, self.base + off)

    def put(self, name, tensor, row):
        t = tensor.contiguous()
        e = self.head[name]
        assert ST[t.dtype] == e["dtype"] and list(t.shape[1:]) == e["shape"][1:], name
        stride = (e["data_offsets"][1] - e["data_offsets"][0]) // e["shape"][0]
        data, off = memoryview(t.view(-1).numpy()).cast("B"), self.base + e["data_offsets"][0] + row * stride
        while data:
            k = os.pwrite(self.fd, data, off)
            data, off = data[k:], off + k

    def close(self):
        os.fsync(self.fd)
        os.close(self.fd)
        os.replace(self.path + ".part", self.path)


def rows(src, info, limit=64 << 20):
    assert info["dtype"] == "F32", info
    shape = info["shape"]
    stride = 4
    for d in shape[1:]:
        stride *= d
    step, row = max(1, limit // stride), 0
    while row < shape[0]:
        n = min(step, shape[0] - row)
        yield row, torch.frombuffer(src.read(n * stride), dtype=torch.float32).view(n, *shape[1:])
        row += n


def finished(path):
    # Writer renames the .part file only after the source checksum matched.
    if os.path.exists(path):
        print(f"  already built: {path}", flush=True)
        return True
    return False


def to_fp16(name, out, local):
    if finished(os.path.join(out, name)):
        return
    src = Source(name, local)
    items = src.header()
    w = Writer(os.path.join(out, name), [(k, torch.float16, i["shape"]) for k, i in items])
    worst = 0.0
    for k, i in items:
        for row, t in rows(src, i):
            worst = max(worst, t.abs().max().item())
            w.put(k, t.to(torch.float16), row)
    src.finish()
    assert worst < 65504, worst
    w.close()


def kind(name):
    if name == "shared.weight":
        return 8, 4096
    if ".layer_norm" in name or "final_layer_norm" in name or "relative_attention_bias" in name:
        return None
    return tuple(SPEC["wo"] if name.endswith(".wo.weight") else SPEC["linear"])


def text_encoder(out, local):
    if finished(os.path.join(out, "text_encoder/umt5_quant.safetensors")):
        return
    srcs = [Source(n, local) for n in SHARDS]
    heads = [s.header() for s in srcs]
    entries = []
    for items in heads:
        for k, i in items:
            q, shape = kind(k), i["shape"]
            if q is None:
                entries.append((k, torch.float16, shape))
                continue
            stem = k[: -len("weight")]
            entries.append((stem + "codes", torch.uint8, [shape[0], shape[1] * q[0] // 8]))
            entries.append((stem + "scale", torch.float16, [shape[0], shape[1] // q[1]]))
            if q[0] == 4:
                entries.append((stem + "offset", torch.float16, [shape[0], shape[1] // q[1]]))
    w = Writer(os.path.join(out, "text_encoder/umt5_quant.safetensors"), entries)
    for s, items in zip(srcs, heads):
        for k, i in items:
            q = kind(k)
            for row, t in rows(s, i, 32 << 20):
                if q is None:
                    w.put(k, t.to(torch.float16), row)
                    continue
                stem = k[: -len("weight")]
                for part, v in zip(("codes", "scale", "offset"), quantize_weight(t, *q)):
                    if v is not None:
                        w.put(stem + part, v, row)
        s.finish()
    w.close()
    json.dump(SPEC, open(os.path.join(out, "text_encoder/umt5_quant.json"), "w"))


def small(out, local):
    for name in SMALL:
        s = Source(name, local)
        if local:
            data = open(os.path.join(local, name), "rb").read()
        else:
            req = urllib.request.Request(BASE + name, headers={"User-Agent": "python-urllib"})
            for t in range(12):
                try:
                    data = urllib.request.urlopen(req, timeout=60).read()
                    break
                except OSError as e:
                    print(f"  retry {name}: {e}", flush=True)
                    time.sleep(5 * (t + 1))
            else:
                raise SystemExit(f"cannot download {name}")
        if hashlib.sha256(data).hexdigest() != SHA[name]:
            raise SystemExit(f"SHA-256 mismatch: {name}")
        if name == "model_index.json":  # three-step distilled checkpoint
            d = json.loads(data)
            d["_class_name"] = "WanDMDPipeline"
            data = json.dumps(d, indent=2).encode()
        with open(os.path.join(out, name), "wb") as f:
            f.write(data)


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    p.add_argument("--out", required=True)
    p.add_argument("--source")
    p.add_argument("--only", choices=["te", "dit", "vae", "small"])
    a = p.parse_args()
    for d in ("scheduler", "text_encoder", "tokenizer", "transformer", "vae"):
        os.makedirs(os.path.join(a.out, d), exist_ok=True)
    t0 = time.time()
    jobs = {"small": lambda: small(a.out, a.source),
            "vae": lambda: to_fp16("vae/diffusion_pytorch_model.safetensors", a.out, a.source),
            "dit": lambda: to_fp16("transformer/diffusion_pytorch_model.safetensors", a.out, a.source),
            "te": lambda: text_encoder(a.out, a.source)}
    for n, job in jobs.items():
        if a.only in (None, n):
            print(n, flush=True)
            job()
            print(f"{n} done at {time.time() - t0:.0f}s", flush=True)
    print("ALL DONE" if a.only is None else "DONE", flush=True)
