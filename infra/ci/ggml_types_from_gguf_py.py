#!/usr/bin/env python3
"""Print llama.cpp gguf-py's ggml type table as JSON, without running it.

Usage: ggml_types_from_gguf_py.py <path/to/gguf-py/gguf/constants.py>

Output: {"<type id>": ["<name>", <block size>, <bytes per block>], ...}

The file is parsed with `ast`, never executed: only the GGMLQuantizationType
enum, the GGML_QUANT_SIZES dict and integer module constants they use (such as
QK_K) are read, and only integer + - * // arithmetic is evaluated. Anything
else is an error. The Go test TestGGMLTypeTableMatchesGGUFPy
(daemon/internal/gguf) compares this output with the validator's table.
"""

import ast
import json
import sys


class Unsupported(Exception):
    pass


def int_expr(node, consts):
    if isinstance(node, ast.Constant) and type(node.value) is int:
        return node.value
    if isinstance(node, ast.Name) and node.id in consts:
        return consts[node.id]
    if isinstance(node, ast.BinOp):
        a, b = int_expr(node.left, consts), int_expr(node.right, consts)
        if isinstance(node.op, ast.Add):
            return a + b
        if isinstance(node.op, ast.Sub):
            return a - b
        if isinstance(node.op, ast.Mult):
            return a * b
        if isinstance(node.op, ast.FloorDiv) and b != 0:
            return a // b
    raise Unsupported(ast.dump(node))


def assigned(stmt):
    """(name, value) for `x = v` or `x: T = v`, else None."""
    if isinstance(stmt, ast.Assign) and len(stmt.targets) == 1 and isinstance(stmt.targets[0], ast.Name):
        return stmt.targets[0].id, stmt.value
    if isinstance(stmt, ast.AnnAssign) and isinstance(stmt.target, ast.Name) and stmt.value is not None:
        return stmt.target.id, stmt.value
    return None


def main() -> int:
    if len(sys.argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2
    with open(sys.argv[1], encoding="utf-8") as f:
        tree = ast.parse(f.read(), sys.argv[1])

    consts, enum, sizes_node = {}, {}, None
    for stmt in tree.body:
        if isinstance(stmt, ast.ClassDef) and stmt.name == "GGMLQuantizationType":
            for s in stmt.body:
                nv = assigned(s)
                if nv:
                    enum[nv[0]] = int_expr(nv[1], {})
            continue
        nv = assigned(stmt)
        if not nv:
            continue
        name, value = nv
        if name == "GGML_QUANT_SIZES":
            sizes_node = value
            continue
        try:
            consts[name] = int_expr(value, consts)
        except Unsupported:
            pass

    if not enum or not isinstance(sizes_node, ast.Dict):
        print("GGMLQuantizationType or GGML_QUANT_SIZES not found", file=sys.stderr)
        return 1

    sizes = {}
    for k, v in zip(sizes_node.keys, sizes_node.values):
        if not (isinstance(k, ast.Attribute) and isinstance(k.value, ast.Name)
                and k.value.id == "GGMLQuantizationType" and k.attr in enum):
            print(f"unexpected GGML_QUANT_SIZES key: {ast.dump(k)}", file=sys.stderr)
            return 1
        if not (isinstance(v, ast.Tuple) and len(v.elts) == 2):
            print(f"unexpected GGML_QUANT_SIZES value for {k.attr}", file=sys.stderr)
            return 1
        sizes[k.attr] = (int_expr(v.elts[0], consts), int_expr(v.elts[1], consts))

    out = {}
    for name, tid in enum.items():
        if name not in sizes:
            print(f"type {name} ({tid}) has no GGML_QUANT_SIZES entry", file=sys.stderr)
            return 1
        out[str(tid)] = [name, sizes[name][0], sizes[name][1]]
    json.dump(out, sys.stdout, indent=1, sort_keys=True)
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Unsupported as e:
        print(f"unsupported expression: {e}", file=sys.stderr)
        sys.exit(1)
