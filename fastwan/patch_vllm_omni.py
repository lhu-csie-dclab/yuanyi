# Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
# SPDX-License-Identifier: Apache-2.0
"""Teach the image's vLLM-Omni to load the 8-bit text encoder that build_model.py writes.

Run once while building the Docker image. Other models are unaffected: the new loader is
used only when the model folder contains text_encoder/umt5_quant.safetensors.
"""
import importlib.util
import os
import shutil

EDITS = [
    ("from vllm_omni.diffusion.models.wan2_2.",
     "from vllm_omni.diffusion.models.wan2_2.umt5_quant import load as load_quantized_umt5\n"
     "from vllm_omni.diffusion.models.wan2_2."),
    ("                UMT5EncoderModel.from_pretrained,\n",
     "                load_quantized_umt5\n"
     "                if os.path.exists(os.path.join(model, \"text_encoder\", \"umt5_quant.safetensors\"))\n"
     "                else UMT5EncoderModel.from_pretrained,\n"),
]

root = importlib.util.find_spec("vllm_omni").submodule_search_locations[0]
folder = os.path.join(root, "diffusion", "models", "wan2_2")
target = os.path.join(folder, "pipeline_wan2_2.py")

with open(target, encoding="utf-8") as f:
    text = f.read()
# The import goes before the first sibling import; the loader call must be unambiguous.
if EDITS[0][0] not in text or text.count(EDITS[1][0]) != 1 or "\nimport os\n" not in text:
    raise SystemExit(f"{target} is not the version this patch was written for (vLLM-Omni 0.34.0)")
for old, new in EDITS:
    text = text.replace(old, new, 1)
compile(text, target, "exec")
with open(target, "w", encoding="utf-8") as f:
    f.write(text)
shutil.copy(os.path.join(os.path.dirname(os.path.abspath(__file__)), "umt5_quant.py"), folder)
print(f"patched {target}")
