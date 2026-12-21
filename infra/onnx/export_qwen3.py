#!/usr/bin/env python3
"""Export a Qwen3 GGUF (Q8_0 or F32) into real ONNX pipeline stages.

The output directory contains:
  - embed.onnx + embed.weights.bin
  - layers-NN-MM.onnx + layers-NN-MM.weights.bin (one stage per layer range)
  - head.onnx + head.weights.bin
  - descriptor.json   pipeline descriptor (schema 0) for the signed manifest
  - files.json        graph/weight sizes and sha256 digests
  - model-info.json   extracted model dimensions and flags

Only standard ai.onnx ops from internal/pipeline.StandardOps are used, with
no control flow, subgraphs or custom ops. Graphs are saved with external
weights (data_location=EXTERNAL) so the graph files stay small and the stage
executor verifies each signed weight file separately.

This is a development/spike tool: it needs `numpy` and `onnx` (see
infra/onnx/README.md). It reads only local GGUF files and writes only under
--out; model weights are never committed to git.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import math
import struct
import sys
from pathlib import Path

import numpy as np
import onnx
from onnx import TensorProto, helper

class GGUFError(RuntimeError):
    pass


def _read_exact(f, n: int) -> bytes:
    b = f.read(n)
    if len(b) != n:
        raise GGUFError("truncated GGUF")
    return b


def _read_u32(f) -> int:
    return struct.unpack("<I", _read_exact(f, 4))[0]


def _read_u64(f) -> int:
    return struct.unpack("<Q", _read_exact(f, 8))[0]


def _read_string(f) -> bytes:
    n = _read_u64(f)
    if n > (1 << 26):
        raise GGUFError("oversized GGUF string")
    return _read_exact(f, n)


def _skip_scalar(f, vtype: int) -> int | float | bool | None:
    if vtype == 0:
        return _read_exact(f, 1)[0]
    if vtype == 1:
        return struct.unpack("<b", _read_exact(f, 1))[0]
    if vtype == 2:
        return struct.unpack("<H", _read_exact(f, 2))[0]
    if vtype == 3:
        return struct.unpack("<h", _read_exact(f, 2))[0]
    if vtype == 4:
        return _read_u32(f)
    if vtype == 5:
        return struct.unpack("<i", _read_exact(f, 4))[0]
    if vtype == 6:
        return struct.unpack("<f", _read_exact(f, 4))[0]
    if vtype == 7:
        return _read_exact(f, 1)[0] != 0
    if vtype == 8:
        _read_string(f)
        return None
    if vtype == 10:
        return _read_u64(f)
    if vtype == 11:
        return struct.unpack("<q", _read_exact(f, 8))[0]
    if vtype == 12:
        return struct.unpack("<d", _read_exact(f, 8))[0]
    raise GGUFError(f"unknown GGUF metadata type {vtype}")


def _skip_value(f, vtype: int):
    if vtype != 9:
        return _skip_scalar(f, vtype)
    elem_type = _read_u32(f)
    count = _read_u64(f)
    if count > (1 << 26):
        raise GGUFError("oversized GGUF array")
    for _ in range(count):
        _skip_value(f, elem_type)
    return None


def parse_gguf(path: Path):
    """Return (data_start, metadata, tensors) with tensor metadata dicts."""
    with path.open("rb") as f:
        magic = _read_exact(f, 4)
        if magic != b"GGUF":
            raise GGUFError("not a GGUF file")
        version = _read_u32(f)
        if version not in (2, 3):
            raise GGUFError(f"unsupported GGUF version {version}")
        n_tensors = _read_u64(f)
        n_kv = _read_u64(f)
        alignment = 32
        metadata = {}
        for _ in range(n_kv):
            key = _read_string(f).decode("utf-8", "replace")
            vtype = _read_u32(f)
            if vtype == 9:
                _skip_value(f, vtype)
            else:
                val = _skip_scalar(f, vtype)
                if key == "general.alignment":
                    alignment = int(val)
                if key in ("general.architecture", "qwen3.embedding_length",
                           "qwen3.block_count", "qwen3.attention.head_count",
                           "qwen3.attention.head_count_kv", "qwen3.context_length"):
                    metadata[key] = val
        tensors = {}
        for _ in range(n_tensors):
            name = _read_string(f).decode("ascii")
            n_dims = _read_u32(f)
            dims = [_read_u64(f) for _ in range(n_dims)]
            ttype = _read_u32(f)
            offset = _read_u64(f)
            tensors[name] = {"dims": dims, "type": ttype, "offset": offset}
        pos = f.tell()
        data_start = (pos + alignment - 1) // alignment * alignment
    return data_start, metadata, tensors


def read_f32_tensor(f, data_start: int, meta) -> np.ndarray:
    dims = meta["dims"]
    elems = math.prod(dims)
    f.seek(data_start + meta["offset"])
    ttype = meta["type"]
    if ttype == 0:  # F32
        raw = _read_exact(f, elems * 4)
        return np.frombuffer(raw, dtype="<f4").astype(np.float32, copy=True)
    if ttype == 8:  # Q8_0: 32 values per 34-byte block (f16 scale + 32 int8)
        if elems % 32 != 0:
            raise GGUFError(f"Q8_0 tensor has {elems} elements (not a multiple of 32)")
        blocks = elems // 32
        raw = _read_exact(f, blocks * 34)
        arr = np.frombuffer(raw, dtype=np.uint8).reshape(blocks, 34)
        scales = arr[:, :2].copy().view("<f2").astype(np.float32).reshape(blocks, 1)
        quants = arr[:, 2:].view(np.int8).astype(np.float32)
        return (scales * quants).reshape(-1).astype(np.float32, copy=False)
    raise GGUFError(f"unsupported tensor type {ttype}")


def matmul_weight(flat: np.ndarray, dims) -> np.ndarray:
    """GGUF matrix [n_in, n_out] (n_in contiguous) -> ONNX B [n_in, n_out]."""
    if len(dims) != 2:
        raise GGUFError(f"matrix weight dims {dims}")
    n_in, n_out = int(dims[0]), int(dims[1])
    return np.ascontiguousarray(flat.reshape(n_out, n_in).T)


def embed_weight(flat: np.ndarray, dims) -> np.ndarray:
    """token_embd [dim, vocab] -> Gather table [vocab, dim]."""
    if len(dims) != 2:
        raise GGUFError(f"embedding dims {dims}")
    dim, vocab = int(dims[0]), int(dims[1])
    return np.ascontiguousarray(flat.reshape(vocab, dim))


class WeightWriter:
    """Writes external tensor data sequentially into one stage weight file."""

    def __init__(self, path: Path):
        self.path = path
        self.f = path.open("wb")
        self.offset = 0
        self.tensors = []

    def add(self, name: str, arr: np.ndarray, elem_type: int) -> TensorProto:
        if elem_type == TensorProto.FLOAT:
            raw = np.ascontiguousarray(arr, dtype="<f4").tobytes()
        elif elem_type == TensorProto.INT64:
            raw = np.ascontiguousarray(arr, dtype="<i8").tobytes()
        else:
            raise ValueError(f"unsupported external elem type {elem_type}")
        self.f.write(raw)
        t = TensorProto()
        t.name = name
        t.data_type = elem_type
        t.dims.extend([int(d) for d in arr.shape])
        t.data_location = TensorProto.EXTERNAL
        for k, v in (("location", self.path.name), ("offset", str(self.offset)), ("length", str(len(raw)))):
            e = t.external_data.add()
            e.key = k
            e.value = v
        self.tensors.append({"name": name, "offset": self.offset, "length": len(raw),
                             "dims": [int(d) for d in arr.shape], "dtype": elem_type})
        self.offset += len(raw)
        return t

    def close(self):
        if self.f is not None:
            self.f.close()
            self.f = None


class GraphBuilder:
    def __init__(self, name: str, weights: WeightWriter, embedded_limit: int = 4 << 20):
        self.name = name
        self.weights = weights
        self.nodes = []
        self.inits = []
        self.used_ops = set()
        self.embedded_total = 0
        self.embedded_limit = embedded_limit
        self.counter = 0

    def _name(self, prefix: str) -> str:
        self.counter += 1
        return f"{prefix}_{self.counter}"

    def node(self, op: str, inputs, outputs, **attrs):
        self.nodes.append(helper.make_node(op, inputs, outputs, name=self._name(op), **attrs))
        self.used_ops.add(op)

    def const(self, name: str, arr: np.ndarray, dtype_np=None, elem_type=None) -> str:
        if dtype_np is not None:
            arr = np.asarray(arr, dtype=dtype_np)
        arr = np.ascontiguousarray(arr)
        if elem_type is None:
            elem_type = TensorProto.FLOAT if arr.dtype == np.float32 else TensorProto.INT64
        nbytes = arr.nbytes
        if nbytes > (1 << 20):
            raise ValueError(f"embedded initializer {name} too big ({nbytes} bytes)")
        self.embedded_total += nbytes
        if self.embedded_total > self.embedded_limit:
            raise ValueError(f"embedded initializer budget exceeded in {self.name}")
        t = helper.make_tensor(name, elem_type, list(arr.shape), arr.flatten().tolist())
        self.inits.append(t)
        return name

    def ext(self, name: str, arr: np.ndarray, elem_type: int) -> str:
        self.inits.append(self.weights.add(name, arr, elem_type))
        return name

    def build(self, input_specs, output_specs):
        model = helper.make_model(
            helper.make_graph(self.nodes, self.name, input_specs, output_specs, initializer=self.inits),
            opset_imports=[helper.make_opsetid("", 17)],
            producer_name="quiltmesh-onnx-export",
        )
        # internal/onnx accepts IR versions up to 12; ONNX Runtime 1.22 supports 9.
        model.ir_version = 9
        return model, sorted(self.used_ops)


def shape_dims_pipeline(shape):
    """Convert [1, 'seq', 1024] to descriptor ShapeDim JSON objects."""
    out = []
    for d in shape:
        if isinstance(d, str):
            out.append({"sequence": True})
        else:
            out.append({"fixed": int(d)})
    return out


def make_vi(name: str, dtype: str, shape):
    np_dtype = {"f32": TensorProto.FLOAT, "i64": TensorProto.INT64, "u32": TensorProto.UINT32}[dtype]
    return helper.make_tensor_value_info(name, np_dtype, shape)


def build_embed_stage(gguf_path: Path, data_start, tensors, out_dir: Path, dim: int, vocab: int, out_name: str = "hidden_00"):
    meta = tensors["token_embd.weight"]
    with gguf_path.open("rb") as f:
        raw = read_f32_tensor(f, data_start, meta)
    table = embed_weight(raw, meta["dims"])
    weights = WeightWriter(out_dir / "embed.weights.bin")
    try:
        b = GraphBuilder("qm_qwen3_embed", weights)
        w = b.ext("embed_weight", table, TensorProto.FLOAT)
        b.node("Gather", [w, "input_ids"], [out_name], axis=0)
        inp = [make_vi("input_ids", "i64", [1, "seq"])]
        out = [make_vi(out_name, "f32", [1, "seq", dim])]
        model, ops = b.build(inp, out)
    finally:
        weights.close()
    path = out_dir / "embed.onnx"
    path.write_bytes(model.SerializeToString())
    onnx.checker.check_model(str(path))
    return {
        "id": "embed", "order": 0, "graph_file": "embed.onnx", "weight_files": ["embed.weights.bin"],
        "inputs": [{"name": "input_ids", "dtype": "i64", "shape": shape_dims_pipeline([1, "seq"])}],
        "outputs": [{"name": out_name, "dtype": "f32", "shape": shape_dims_pipeline([1, "seq", dim])}],
        "ops": ops, "max_batch": 4, "context_max": None,  # context_max filled by caller
    }


def add_rms_norm(b: GraphBuilder, x: str, w: str, eps: str, pfx: str) -> str:
    names = {k: f"{pfx}_{k}" for k in ("sq", "ms", "var", "std", "rstd", "xr", "out")}
    b.node("Mul", [x, x], [names["sq"]])
    b.node("ReduceMean", [names["sq"]], [names["ms"]], axes=[-1], keepdims=1)
    b.node("Add", [names["ms"], eps], [names["var"]])
    b.node("Sqrt", [names["var"]], [names["std"]])
    b.node("Reciprocal", [names["std"]], [names["rstd"]])
    b.node("Mul", [x, names["rstd"]], [names["xr"]])
    b.node("Mul", [names["xr"], w], [names["out"]])
    return names["out"]


def shape_prefix_2d(b: GraphBuilder, x: str, suffix_init: str, pfx: str) -> str:
    """Return Concat(Slice(Shape(x), 0, 2), suffix_init) = [d0, d1, *suffix]."""
    shp = f"{pfx}_shape"
    b.node("Shape", [x], [shp])
    pre = f"{pfx}_pre"
    starts = b.const(f"{pfx}_starts", np.array([0], dtype=np.int64))
    ends = b.const(f"{pfx}_ends", np.array([2], dtype=np.int64))
    axes = b.const(f"{pfx}_axes", np.array([0], dtype=np.int64))
    b.node("Slice", [shp, starts, ends, axes], [pre])
    out = f"{pfx}_target"
    b.node("Concat", [pre, suffix_init], [out], axis=0)
    return out


def apply_rope_tables(b: GraphBuilder, x: str, prefix: str, cos4: str, sin4: str, half: int, head_dim: int) -> str:
    """Apply NeoX RoPE to x [1,S,H,hd] using pre-broadcast cos/sin [1,S,1,hd]."""
    first_s = b.const(f"{prefix}_slice_starts0", np.array([0], dtype=np.int64))
    first_e = b.const(f"{prefix}_slice_ends0", np.array([half], dtype=np.int64))
    second_s = b.const(f"{prefix}_slice_starts1", np.array([half], dtype=np.int64))
    second_e = b.const(f"{prefix}_slice_ends1", np.array([head_dim], dtype=np.int64))
    slice_axes = b.const(f"{prefix}_slice_axes", np.array([3], dtype=np.int64))
    x1 = f"{prefix}_x1"
    x2 = f"{prefix}_x2"
    b.node("Slice", [x, first_s, first_e, slice_axes], [x1])
    b.node("Slice", [x, second_s, second_e, slice_axes], [x2])
    negx2 = f"{prefix}_negx2"
    b.node("Neg", [x2], [negx2])
    rot = f"{prefix}_rot"
    b.node("Concat", [negx2, x1], [rot], axis=3)
    a = f"{prefix}_a"
    c = f"{prefix}_c"
    out = f"{prefix}_out"
    b.node("Mul", [x, cos4], [a])
    b.node("Mul", [rot, sin4], [c])
    b.node("Add", [a, c], [out])
    return out


def apply_rope(b: GraphBuilder, x: str, prefix: str, cos: str, sin: str, max_seq: int, half: int, head_dim: int) -> str:
    """NeoX RoPE on x [1,S,H,128] using cos/sin tables [max_seq,128]."""
    shp = f"{prefix}_shape"
    b.node("Shape", [x], [shp])
    s_idx = b.const(f"{prefix}_sidx", np.array([1], dtype=np.int64))
    seq = f"{prefix}_seq"
    b.node("Gather", [shp, s_idx], [seq], axis=0)
    hd = b.const(f"{prefix}_hd", np.array([head_dim], dtype=np.int64))
    ends = f"{prefix}_ends"
    b.node("Concat", [seq, hd], [ends], axis=0)
    starts2 = b.const(f"{prefix}_starts", np.array([0, 0], dtype=np.int64))
    axes2 = b.const(f"{prefix}_axes", np.array([0, 1], dtype=np.int64))
    cos_s = f"{prefix}_cos"
    sin_s = f"{prefix}_sin"
    b.node("Slice", [cos, starts2, ends, axes2], [cos_s])
    b.node("Slice", [sin, starts2, ends, axes2], [sin_s])
    cos4 = f"{prefix}_cos4"
    sin4 = f"{prefix}_sin4"
    unsq_axes = b.const(f"{prefix}_unsq_axes", np.array([0, 2], dtype=np.int64))
    b.node("Unsqueeze", [cos_s, unsq_axes], [cos4])
    b.node("Unsqueeze", [sin_s, unsq_axes], [sin4])
    return apply_rope_tables(b, x, prefix, cos4, sin4, half, head_dim)


def add_layer(b: GraphBuilder, x: str, layer: int, weights: dict, cos: str, sin: str, mask: str,
              eps: str, scale: str, max_seq: int, n_head: int, n_kv: int, head_dim: int, dim: int,
              hidden: int, kv_indices: str, final_out: str | None = None):
    p = f"L{layer}"
    # Attention RMSNorm + QKV.
    an = add_rms_norm(b, x, weights["an"], eps, f"{p}_an")
    q = f"{p}_q_raw"
    k = f"{p}_k_raw"
    v = f"{p}_v_raw"
    b.node("MatMul", [an, weights["wq"]], [q])
    b.node("MatMul", [an, weights["wk"]], [k])
    b.node("MatMul", [an, weights["wv"]], [v])

    q_shape = b.const(f"{p}_qshape_tail", np.array([n_head, head_dim], dtype=np.int64))
    k_shape = b.const(f"{p}_kshape_tail", np.array([n_kv, head_dim], dtype=np.int64))
    v_shape = b.const(f"{p}_vshape_tail", np.array([n_kv, head_dim], dtype=np.int64))
    q4 = f"{p}_q4"
    k4 = f"{p}_k4"
    v4 = f"{p}_v4"
    b.node("Reshape", [q, shape_prefix_2d(b, q, q_shape, f"{p}_qr")], [q4])
    b.node("Reshape", [k, shape_prefix_2d(b, k, k_shape, f"{p}_kr")], [k4])
    b.node("Reshape", [v, shape_prefix_2d(b, v, v_shape, f"{p}_vr")], [v4])

    # Per-head QK RMSNorm.
    qn = add_rms_norm(b, q4, weights["q_norm"], eps, f"{p}_qn")
    kn = add_rms_norm(b, k4, weights["k_norm"], eps, f"{p}_kn")

    # RoPE.
    q_rope = apply_rope(b, qn, f"{p}_qrope", cos, sin, max_seq, head_dim // 2, head_dim)
    k_rope = apply_rope(b, kn, f"{p}_krope", cos, sin, max_seq, head_dim // 2, head_dim)

    # Attention layout [1,H,S,Hd] and KV output [1,n_kv,S,Hd].
    q_t = f"{p}_qt"
    k_t = f"k_l{layer}"
    v_t = f"v_l{layer}"
    b.node("Transpose", [q_rope], [q_t], perm=[0, 2, 1, 3])
    b.node("Transpose", [k_rope], [k_t], perm=[0, 2, 1, 3])
    b.node("Transpose", [v4], [v_t], perm=[0, 2, 1, 3])
    b.node("Gather", [k_t, kv_indices], [f"{p}_ke"], axis=1)
    b.node("Gather", [v_t, kv_indices], [f"{p}_ve"], axis=1)
    kt_t = f"{p}_ktt"
    b.node("Transpose", [f"{p}_ke"], [kt_t], perm=[0, 1, 3, 2])
    scores = f"{p}_scores"
    b.node("MatMul", [q_t, kt_t], [scores])
    scaled = f"{p}_scaled"
    b.node("Mul", [scores, scale], [scaled])

    # Slice the precomputed causal mask to [1,1,S,S].
    shp_scores = f"{p}_sshape"
    b.node("Shape", [scores], [shp_scores])
    s_idx = b.const(f"{p}_sidx", np.array([2], dtype=np.int64))
    seq = f"{p}_seq"
    b.node("Gather", [shp_scores, s_idx], [seq], axis=0)
    m_ends = f"{p}_mends"
    b.node("Concat", [b.const(f"{p}_ones", np.array([1, 1], dtype=np.int64)), seq, seq], [m_ends], axis=0)
    m_starts = b.const(f"{p}_mstarts", np.array([0, 0, 0, 0], dtype=np.int64))
    m_axes = b.const(f"{p}_maxes", np.array([0, 1, 2, 3], dtype=np.int64))
    m_slice = f"{p}_mask"
    b.node("Slice", [mask, m_starts, m_ends, m_axes], [m_slice])
    masked = f"{p}_masked"
    b.node("Add", [scaled, m_slice], [masked])
    probs = f"{p}_probs"
    b.node("Softmax", [masked], [probs], axis=-1)
    ctx = f"{p}_ctx"
    b.node("MatMul", [probs, f"{p}_ve"], [ctx])
    ctx_merged = f"{p}_ctxm"
    b.node("Transpose", [ctx], [ctx_merged], perm=[0, 2, 1, 3])
    ctx_flat = f"{p}_ctxf"
    tail = b.const(f"{p}_ctx_tail", np.array([n_head * head_dim], dtype=np.int64))
    b.node("Reshape", [ctx_merged, shape_prefix_2d(b, ctx_merged, tail, f"{p}_cf")], [ctx_flat])
    attn_out = f"{p}_attnout"
    b.node("MatMul", [ctx_flat, weights["wo"]], [attn_out])
    h1 = f"{p}_h1"
    b.node("Add", [x, attn_out], [h1])

    # SwiGLU MLP.
    fn = add_rms_norm(b, h1, weights["fn_w"], eps, f"{p}_fn")
    gate = f"{p}_gate"
    up = f"{p}_up"
    b.node("MatMul", [fn, weights["wg"]], [gate])
    b.node("MatMul", [fn, weights["wu"]], [up])
    sig = f"{p}_sig"
    silu = f"{p}_silu"
    b.node("Sigmoid", [gate], [sig])
    b.node("Mul", [gate, sig], [silu])
    prod = f"{p}_prod"
    b.node("Mul", [silu, up], [prod])
    down = f"{p}_down"
    b.node("MatMul", [prod, weights["wd"]], [down])
    y = final_out if final_out else f"{p}_out"
    b.node("Add", [h1, down], [y])
    return y, k_t, v_t


def add_layer_stateful(b: GraphBuilder, x: str, layer: int, weights: dict, cos4: str, sin4: str,
                       mask4: str, positions: str, cache_indices: str, eps: str, scale: str,
                       max_seq: int, n_head: int, n_kv: int, head_dim: int, dim: int,
                       hidden: int, kv_indices: str, cache_len: int,
                       final_out: str | None = None):
    """One Qwen3 layer with fixed-shape KV cache inputs/outputs and RoPE positions."""
    p = f"L{layer}"
    k_in = f"k_in_l{layer}"
    v_in = f"v_in_l{layer}"
    k_out = f"k_out_l{layer}"
    v_out = f"v_out_l{layer}"
    an = add_rms_norm(b, x, weights["an"], eps, f"{p}_an")
    q = f"{p}_q_raw"
    k = f"{p}_k_raw"
    v = f"{p}_v_raw"
    b.node("MatMul", [an, weights["wq"]], [q])
    b.node("MatMul", [an, weights["wk"]], [k])
    b.node("MatMul", [an, weights["wv"]], [v])

    q_shape = b.const(f"{p}_qshape_tail", np.array([n_head, head_dim], dtype=np.int64))
    k_shape = b.const(f"{p}_kshape_tail", np.array([n_kv, head_dim], dtype=np.int64))
    v_shape = b.const(f"{p}_vshape_tail", np.array([n_kv, head_dim], dtype=np.int64))
    q4 = f"{p}_q4"
    k4 = f"{p}_k4"
    v4 = f"{p}_v4"
    b.node("Reshape", [q, shape_prefix_2d(b, q, q_shape, f"{p}_qr")], [q4])
    b.node("Reshape", [k, shape_prefix_2d(b, k, k_shape, f"{p}_kr")], [k4])
    b.node("Reshape", [v, shape_prefix_2d(b, v, v_shape, f"{p}_vr")], [v4])

    qn = add_rms_norm(b, q4, weights["q_norm"], eps, f"{p}_qn")
    kn = add_rms_norm(b, k4, weights["k_norm"], eps, f"{p}_kn")
    q_rope = apply_rope_tables(b, qn, f"{p}_qrope", cos4, sin4, head_dim // 2, head_dim)
    k_rope = apply_rope_tables(b, kn, f"{p}_krope", cos4, sin4, head_dim // 2, head_dim)

    q_t = f"{p}_qt"
    k_t = f"{p}_kt"
    v_t = f"{p}_vt"
    b.node("Transpose", [q_rope], [q_t], perm=[0, 2, 1, 3])
    b.node("Transpose", [k_rope], [k_t], perm=[0, 2, 1, 3])
    b.node("Transpose", [v4], [v_t], perm=[0, 2, 1, 3])

    # Scatter the new K/V rows into the fixed-shape cache at positions.
    upd_shape = b.const(f"{p}_upd_shape", np.array([-1, head_dim], dtype=np.int64))
    k_upd = f"{p}_k_upd"
    v_upd = f"{p}_v_upd"
    b.node("Reshape", [k_t, upd_shape], [k_upd])
    b.node("Reshape", [v_t, upd_shape], [v_upd])
    b.node("ScatterND", [k_in, cache_indices, k_upd], [k_out])
    b.node("ScatterND", [v_in, cache_indices, v_upd], [v_out])

    # GQA-expanded attention over the full fixed-shape cache; mask rows are
    # gathered by absolute query positions so decode steps see the cache prefix.
    b.node("Gather", [k_out, kv_indices], [f"{p}_ke"], axis=1)
    b.node("Gather", [v_out, kv_indices], [f"{p}_ve"], axis=1)
    kt_t = f"{p}_ktt"
    b.node("Transpose", [f"{p}_ke"], [kt_t], perm=[0, 1, 3, 2])
    scores = f"{p}_scores"
    b.node("MatMul", [q_t, kt_t], [scores])
    scaled = f"{p}_scaled"
    b.node("Mul", [scores, scale], [scaled])
    masked = f"{p}_masked"
    b.node("Add", [scaled, mask4], [masked])
    probs = f"{p}_probs"
    b.node("Softmax", [masked], [probs], axis=-1)
    ctx = f"{p}_ctx"
    b.node("MatMul", [probs, f"{p}_ve"], [ctx])
    ctx_merged = f"{p}_ctxm"
    b.node("Transpose", [ctx], [ctx_merged], perm=[0, 2, 1, 3])
    ctx_flat = f"{p}_ctxf"
    tail = b.const(f"{p}_ctx_tail", np.array([n_head * head_dim], dtype=np.int64))
    b.node("Reshape", [ctx_merged, shape_prefix_2d(b, ctx_merged, tail, f"{p}_cf")], [ctx_flat])
    attn_out = f"{p}_attnout"
    b.node("MatMul", [ctx_flat, weights["wo"]], [attn_out])
    h1 = f"{p}_h1"
    b.node("Add", [x, attn_out], [h1])

    fn = add_rms_norm(b, h1, weights["fn_w"], eps, f"{p}_fn")
    gate = f"{p}_gate"
    up = f"{p}_up"
    b.node("MatMul", [fn, weights["wg"]], [gate])
    b.node("MatMul", [fn, weights["wu"]], [up])
    sig = f"{p}_sig"
    silu = f"{p}_silu"
    b.node("Sigmoid", [gate], [sig])
    b.node("Mul", [gate, sig], [silu])
    prod = f"{p}_prod"
    b.node("Mul", [silu, up], [prod])
    down = f"{p}_down"
    b.node("MatMul", [prod, weights["wd"]], [down])
    y = final_out if final_out else f"{p}_out"
    b.node("Add", [h1, down], [y])
    return y, k_out, v_out


def build_cache_indices(b: GraphBuilder, positions: str, n_kv: int, head_dim: int, pfx: str) -> str:
    """Build ScatterND indices [n_kv*S, 3] (batch=0, kv_head, position)."""
    zero_scalar = b.const(f"{pfx}_zero_scalar", np.array(0, dtype=np.int64))
    heads2d = b.const(f"{pfx}_heads2d", np.arange(n_kv, dtype=np.int64).reshape(n_kv, 1))
    zero_heads = b.const(f"{pfx}_zero_heads", np.zeros((n_kv, 1), dtype=np.int64))
    pos_row = f"{pfx}_pos_row"
    b.node("Unsqueeze", [positions, b.const(f"{pfx}_pos_unsq_axis", np.array([0], dtype=np.int64))], [pos_row])
    zero_row = f"{pfx}_zero_row"
    b.node("Mul", [pos_row, zero_scalar], [zero_row])
    head_grid = f"{pfx}_head_grid"
    pos_grid = f"{pfx}_pos_grid"
    b.node("Add", [heads2d, zero_row], [head_grid])
    b.node("Add", [zero_heads, pos_row], [pos_grid])
    flat_shape = b.const(f"{pfx}_flat_shape", np.array([-1], dtype=np.int64))
    col_shape = b.const(f"{pfx}_col_shape", np.array([-1, 1], dtype=np.int64))
    head_flat = f"{pfx}_head_flat"
    pos_flat = f"{pfx}_pos_flat"
    b.node("Reshape", [head_grid, flat_shape], [head_flat])
    b.node("Reshape", [pos_grid, flat_shape], [pos_flat])
    batch_flat = f"{pfx}_batch_flat"
    b.node("Mul", [head_flat, zero_scalar], [batch_flat])
    batch_col = f"{pfx}_batch_col"
    head_col = f"{pfx}_head_col"
    pos_col = f"{pfx}_pos_col"
    b.node("Reshape", [batch_flat, col_shape], [batch_col])
    b.node("Reshape", [head_flat, col_shape], [head_col])
    b.node("Reshape", [pos_flat, col_shape], [pos_col])
    indices = f"{pfx}_indices"
    b.node("Concat", [batch_col, head_col, pos_col], [indices], axis=1)
    return indices


def build_layer_stage(gguf_path: Path, data_start, tensors, out_dir: Path, start: int, end: int,
                      dim: int, hidden: int, n_head: int, n_kv: int, head_dim: int, vocab: int,
                      max_seq: int, rope_theta: float, eps: float,
                      input_name: str = "hidden", output_name: str = "hidden_out",
                      cache_len: int | None = None):
    stage_id = f"layers-{start:02d}-{end - 1:02d}"
    graph_name = f"{stage_id}.onnx"
    weights_file = f"{stage_id}.weights.bin"
    stateful = cache_len is not None
    weights = WeightWriter(out_dir / weights_file)
    try:
        b = GraphBuilder(f"qm_qwen3_{stage_id.replace('-', '_')}", weights)
        weights_by_layer = []
        for layer in range(start, end):
            p = f"L{layer}"
            prefix = f"blk.{layer}."
            wm = {}
            for tag, short, transposed in (
                ("attn_norm", "an", False),
                ("attn_q", "wq", True),
                ("attn_k", "wk", True),
                ("attn_v", "wv", True),
                ("attn_output", "wo", True),
                ("attn_q_norm", "q_norm", False),
                ("attn_k_norm", "k_norm", False),
                ("ffn_norm", "fn_w", False),
                ("ffn_gate", "wg", True),
                ("ffn_up", "wu", True),
                ("ffn_down", "wd", True),
            ):
                meta = tensors[prefix + tag + ".weight"]
                with gguf_path.open("rb") as f:
                    flat = read_f32_tensor(f, data_start, meta)
                if transposed:
                    arr = matmul_weight(flat, meta["dims"])
                else:
                    arr = np.ascontiguousarray(flat.astype(np.float32, copy=False))
                name = f"{p}_{short}"
                wm[short] = b.ext(name, arr, TensorProto.FLOAT)
            weights_by_layer.append(wm)

        inv_freq = 1.0 / (rope_theta ** (np.arange(0, head_dim // 2, dtype=np.float64) * 2.0 / head_dim))
        pos = np.arange(max_seq, dtype=np.float64)[:, None]
        angles = pos * inv_freq[None, :]
        cos_half = np.cos(angles).astype(np.float32)
        sin_half = np.sin(angles).astype(np.float32)
        cos_tab = b.const("rope_cos", np.concatenate([cos_half, cos_half], axis=1).astype(np.float32))
        sin_tab = b.const("rope_sin", np.concatenate([sin_half, sin_half], axis=1).astype(np.float32))
        eps_c = b.const("rms_eps", np.array(eps, dtype=np.float32))
        scale_c = b.const("attn_scale", np.array(1.0 / math.sqrt(head_dim), dtype=np.float32))
        kv_indices = b.const("kv_head_indices", np.array([h * n_kv // n_head for h in range(n_head)], dtype=np.int64))

        inputs_desc = [{"name": input_name, "dtype": "f32", "shape": shape_dims_pipeline([1, "seq", dim])}]
        outputs_desc = []
        inp_vi = [make_vi(input_name, "f32", [1, "seq", dim])]
        out_vi = []
        states = []
        x = input_name
        state_cache_shape_json = [{"fixed": 1}, {"fixed": n_kv}, {"fixed": int(cache_len or 0)}, {"fixed": head_dim}]

        if stateful:
            assert cache_len is not None
            # Query positions are pos_in..pos_in+S-1; pos_out advances by S.
            shp = "stage_hidden_shape"
            b.node("Shape", [x], [shp])
            seq_vec = "stage_seq_vec"
            b.node("Gather", [shp, b.const("stage_seq_idx", np.array([1], dtype=np.int64))], [seq_vec], axis=0)
            pos_scalar = "stage_pos_scalar"
            seq_scalar = "stage_seq_scalar"
            squeeze_axes = b.const("stage_squeeze_axes", np.array([0], dtype=np.int64))
            b.node("Squeeze", ["pos_in", squeeze_axes], [pos_scalar])
            b.node("Squeeze", [seq_vec, squeeze_axes], [seq_scalar])
            pos_end = "stage_pos_end"
            b.node("Add", [pos_scalar, seq_scalar], [pos_end])
            one_i64 = b.const("stage_one_i64", np.array(1, dtype=np.int64))
            positions = "stage_positions"
            b.node("Range", [pos_scalar, pos_end, one_i64], [positions])
            b.node("Add", ["pos_in", seq_vec], ["pos_out"])

            cos_rows = "stage_cos_rows"
            sin_rows = "stage_sin_rows"
            b.node("Gather", [cos_tab, positions], [cos_rows], axis=0)
            b.node("Gather", [sin_tab, positions], [sin_rows], axis=0)
            unsq_axes = b.const("stage_unsq_axes", np.array([0, 2], dtype=np.int64))
            cos4 = "stage_cos4"
            sin4 = "stage_sin4"
            b.node("Unsqueeze", [cos_rows, unsq_axes], [cos4])
            b.node("Unsqueeze", [sin_rows, unsq_axes], [sin4])

            causal = (np.arange(cache_len, dtype=np.int64)[None, :] >
                      np.arange(max_seq, dtype=np.int64)[:, None])
            mask_table = np.where(causal, -1e9, 0.0).astype(np.float32)
            mask_const = b.const("state_mask_table", mask_table)
            mask_rows = "stage_mask_rows"
            b.node("Gather", [mask_const, positions], [mask_rows], axis=0)
            mask_axes = b.const("stage_mask_axes", np.array([0, 1], dtype=np.int64))
            mask4 = "stage_mask4"
            b.node("Unsqueeze", [mask_rows, mask_axes], [mask4])

            cache_indices = build_cache_indices(b, positions, n_kv, head_dim, "stage_cache")
            inputs_desc.append({"name": "pos_in", "dtype": "i64", "shape": [{"fixed": 1}]})
            inp_vi.append(make_vi("pos_in", "i64", [1]))
            outputs_desc.append({"name": "pos_out", "dtype": "i64", "shape": [{"fixed": 1}]})
            out_vi.append(make_vi("pos_out", "i64", [1]))
            states.append({"key": "pos", "kind": "hidden", "input": "pos_in", "output": "pos_out"})
            for layer in range(start, end):
                for kp in ("k", "v"):
                    in_name = f"{kp}_in_l{layer}"
                    out_name_state = f"{kp}_out_l{layer}"
                    inputs_desc.append({"name": in_name, "dtype": "f32", "shape": state_cache_shape_json})
                    inp_vi.append(make_vi(in_name, "f32", [1, n_kv, cache_len, head_dim]))
                    outputs_desc.append({"name": out_name_state, "dtype": "f32", "shape": state_cache_shape_json})
                    out_vi.append(make_vi(out_name_state, "f32", [1, n_kv, cache_len, head_dim]))
                    states.append({
                        "key": f"{kp}_l{layer}", "kind": "kv",
                        "input": in_name, "output": out_name_state,
                    })

        if stateful:
            kv_outputs = []
            for layer in range(start, end):
                is_last = layer == end - 1
                x, k_out, v_out = add_layer_stateful(
                    b, x, layer, weights_by_layer[layer - start], cos4, sin4, mask4, positions,
                    cache_indices, eps_c, scale_c, max_seq, n_head, n_kv, head_dim, dim, hidden,
                    kv_indices, int(cache_len), output_name if is_last else None)
                kv_outputs.append((f"k_out_l{layer}", k_out))
                kv_outputs.append((f"v_out_l{layer}", v_out))
            outputs_desc.insert(0, {"name": output_name, "dtype": "f32", "shape": shape_dims_pipeline([1, "seq", dim])})
            out_vi.insert(0, make_vi(output_name, "f32", [1, "seq", dim]))
            # Reorder outputs: hidden, pos_out, then cache outputs matching inputs.
            outputs_desc = [outputs_desc[0], outputs_desc[1]] + [
                m for m in outputs_desc[2:]
                if m["name"].startswith(("k_out_", "v_out_"))
            ]
            out_vi = [out_vi[0], out_vi[1]] + [
                m for m in out_vi[2:]
                if m.name.startswith(("k_out_", "v_out_"))
            ]
        else:
            if cache_len is None:
                causal = np.triu(np.full((max_seq, max_seq), -1e9, dtype=np.float32), k=1)
                mask_tab = b.const("causal_mask", causal.reshape(1, 1, max_seq, max_seq))
            kv_outputs = []
            for layer in range(start, end):
                is_last = layer == end - 1
                x, k_t, v_t = add_layer(b, x, layer, weights_by_layer[layer - start], cos_tab, sin_tab, mask_tab,
                                        eps_c, scale_c, max_seq, n_head, n_kv, head_dim, dim, hidden, kv_indices,
                                        output_name if is_last else None)
                kv_outputs.append((f"k_l{layer}", k_t))
                kv_outputs.append((f"v_l{layer}", v_t))
            outputs = [(output_name, x)] + kv_outputs
            out_vi = []
            for name, _ in outputs:
                if name == output_name:
                    out_vi.append(make_vi(output_name, "f32", [1, "seq", dim]))
                else:
                    out_vi.append(make_vi(name, "f32", [1, n_kv, "seq", head_dim]))
            outputs_desc = [{"name": output_name, "dtype": "f32", "shape": shape_dims_pipeline([1, "seq", dim])}]
            for layer in range(start, end):
                for kp in ("k", "v"):
                    outputs_desc.append({
                        "name": f"{kp}_l{layer}", "dtype": "f32",
                        "shape": shape_dims_pipeline([1, n_kv, "seq", head_dim]),
                    })
        model, ops = b.build(inp_vi, out_vi)
    finally:
        weights.close()
    graph_path = out_dir / graph_name
    graph_path.write_bytes(model.SerializeToString())
    onnx.checker.check_model(str(graph_path))
    stage = {
        "id": stage_id, "order": 0, "graph_file": graph_name, "weight_files": [weights_file],
        "inputs": inputs_desc, "outputs": outputs_desc, "ops": ops,
        "max_batch": 4, "context_max": None,
    }
    if stateful:
        stage["states"] = states
    return stage


def build_head_stage(gguf_path: Path, data_start, tensors, out_dir: Path, dim: int, vocab: int, eps: float, input_name: str = "hidden"):
    meta_norm = tensors["output_norm.weight"]
    meta_emb = tensors["token_embd.weight"]
    with gguf_path.open("rb") as f:
        norm = read_f32_tensor(f, data_start, meta_norm)
        emb = read_f32_tensor(f, data_start, meta_emb)
    # lm_head is tied to token_embd in Qwen3: logits = normed @ token_embd^T.
    lm_head = matmul_weight(emb, [dim, vocab])
    weights = WeightWriter(out_dir / "head.weights.bin")
    try:
        b = GraphBuilder("qm_qwen3_head", weights)
        wnorm = b.ext("output_norm", np.ascontiguousarray(norm.astype(np.float32)), TensorProto.FLOAT)
        wlm = b.ext("lm_head", lm_head, TensorProto.FLOAT)
        eps_c = b.const("rms_eps", np.array(eps, dtype=np.float32))
        normed = add_rms_norm(b, input_name, wnorm, eps_c, "head_norm")
        b.node("MatMul", [normed, wlm], ["logits"])
        inp = [make_vi(input_name, "f32", [1, "seq", dim])]
        out = [make_vi("logits", "f32", [1, "seq", vocab])]
        model, ops = b.build(inp, out)
    finally:
        weights.close()
    path = out_dir / "head.onnx"
    path.write_bytes(model.SerializeToString())
    onnx.checker.check_model(str(path))
    return {
        "id": "head", "order": 0, "graph_file": "head.onnx", "weight_files": ["head.weights.bin"],
        "inputs": [{"name": input_name, "dtype": "f32", "shape": shape_dims_pipeline([1, "seq", dim])}],
        "outputs": [{"name": "logits", "dtype": "f32", "shape": shape_dims_pipeline([1, "seq", vocab])}],
        "ops": ops, "max_batch": 4, "context_max": None,
    }


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--gguf", required=True, type=Path)
    ap.add_argument("--out", required=True, type=Path)
    ap.add_argument("--layers-per-stage", type=int, default=4)
    ap.add_argument("--max-seq", type=int, default=256)
    ap.add_argument("--stateful", action="store_true", help="emit fixed-shape KV-cache states and absolute-position RoPE for multi-step decode")
    ap.add_argument("--state-len", type=int, default=64, help="fixed KV-cache/context length when --stateful")
    ap.add_argument("--rope-theta", type=float, default=1e6)
    ap.add_argument("--rms-eps", type=float, default=1e-6)
    args = ap.parse_args()
    if args.layers_per_stage <= 0:
        ap.error("--layers-per-stage must be positive")
    if args.stateful and args.state_len <= 0:
        ap.error("--state-len must be positive")
    if args.max_seq <= 0:
        ap.error("--max-seq must be positive")
    table_len = max(args.max_seq, args.state_len) if args.stateful else args.max_seq
    context_max = args.state_len if args.stateful else args.max_seq
    out_dir: Path = args.out
    out_dir.mkdir(parents=True, exist_ok=True)

    data_start, meta, tensors = parse_gguf(args.gguf)
    emb_meta = tensors["token_embd.weight"]
    dim = int(emb_meta["dims"][0])
    vocab = int(emb_meta["dims"][1])
    q_meta = tensors["blk.0.attn_q.weight"]
    k_meta = tensors["blk.0.attn_k.weight"]
    qnorm_meta = tensors["blk.0.attn_q_norm.weight"]
    head_dim = int(qnorm_meta["dims"][0])
    n_head = int(q_meta["dims"][1]) // head_dim
    n_kv = int(k_meta["dims"][1]) // head_dim
    hidden = int(tensors["blk.0.ffn_gate.weight"]["dims"][1])
    n_layers = 0
    while f"blk.{n_layers}.attn_norm.weight" in tensors:
        n_layers += 1
    if n_layers == 0:
        raise GGUFError("no blk.N.attn_norm.weight tensors found")
    print(f"model dim={dim} vocab={vocab} layers={n_layers} heads={n_head} kv_heads={n_kv} "
          f"head_dim={head_dim} ffn={hidden}", flush=True)

    stages = []
    hidden_name = "hidden_00"
    stages.append(build_embed_stage(args.gguf, data_start, tensors, out_dir, dim, vocab, hidden_name))
    print("wrote embed stage", flush=True)
    order = 1
    for start in range(0, n_layers, args.layers_per_stage):
        end = min(n_layers, start + args.layers_per_stage)
        out_name = f"hidden_{order:02d}"
        st = build_layer_stage(args.gguf, data_start, tensors, out_dir, start, end,
                               dim, hidden, n_head, n_kv, head_dim, vocab,
                               table_len, args.rope_theta, args.rms_eps,
                               input_name=hidden_name, output_name=out_name,
                               cache_len=args.state_len if args.stateful else None)
        st["order"] = order
        order += 1
        stages.append(st)
        hidden_name = out_name
        print(f"wrote {st['id']} stage ops={','.join(st['ops'])}", flush=True)
    head = build_head_stage(args.gguf, data_start, tensors, out_dir, dim, vocab, args.rms_eps, input_name=hidden_name)
    head["order"] = order
    stages.append(head)
    for st in stages:
        st["context_max"] = context_max

    edges = []
    for a, b in zip(stages, stages[1:]):
        edges.append({"from": a["id"], "to": b["id"]})
    descriptor = {
        "schema": 0,
        "variant_format": "onnx",
        "stages": stages,
        "edges": edges,
        "allowed_compression": ["none"],
    }
    (out_dir / "descriptor.json").write_text(json.dumps(descriptor, indent=2) + "\n")

    files = []
    for path in sorted(out_dir.iterdir()):
        if path.name in ("descriptor.json", "files.json", "model-info.json"):
            continue
        if path.is_file():
            files.append({"path": path.name, "size": path.stat().st_size, "sha256": sha256_file(path)})
    (out_dir / "files.json").write_text(json.dumps(files, indent=2) + "\n")
    info = {
        "source_name": args.gguf.name,
        "dim": dim, "vocab": vocab, "layers": n_layers,
        "heads": n_head, "kv_heads": n_kv, "head_dim": head_dim, "ffn": hidden,
        "max_seq": table_len, "stateful": args.stateful,
        "state_len": args.state_len if args.stateful else 0,
        "rope_theta": args.rope_theta, "rms_eps": args.rms_eps,
        "layers_per_stage": args.layers_per_stage,
        "note": "Weights are Q8_0 dequantized to F32 external data; activation math is F32.",
    }
    (out_dir / "model-info.json").write_text(json.dumps(info, indent=2) + "\n")
    print(f"wrote {len(stages)} stages to {out_dir}", flush=True)


if __name__ == "__main__":
    try:
        main()
    except (GGUFError, OSError, ValueError) as exc:
        print(f"export_qwen3: {exc}", file=sys.stderr)
        sys.exit(1)
