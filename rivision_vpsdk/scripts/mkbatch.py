#!/usr/bin/env python3
"""Convert a static-batch-1 ONNX model into a static-batch-B ONNX model.

WHY
---
The SpacemiT execution provider of the SpacemiT K3 does NOT support a
dynamic batch dimension: the batch of the session is PINNED by the first
run, and the provider REFUSES a blob whose batch does not match
("Got invalid dimensions for input: images ... Got: 1 Expected: 4").

The batch is therefore a property of the MODEL FILE.  The runtime does not
convert anything: a conversion costs about a second and it would be done at
every start of the pipeline.  It is done ONCE, at the deployment.

WHAT IT PATCHES
---------------
The yolov8 / PPQ graphs hardcode the batch in four places:

  1. the shape of the input tensor          [1, 3, H, W]
  2. the target of the Reshape nodes         [1, 144, -1] / [1, 4, 16, 8400]
  3. the shape of every value_info and of every output
  4. the constants that carry a leading 1 axis on the BATCH

The convolution weights are batch independent: they are NOT touched.

THE CONSTANTS
-------------
The constants that carry a leading 1 axis are NOT tiled: the weights have
their output channel on axis 0 (not the batch), and the spatial constants
([1, 2, 8400] grids) rely on the broadcast against the batch axis.  Tiling
them would break the graph.

SAFETY
------
The conversion was verified on the reference engine (the x86 cpu provider
of the onnxruntime): the outputs of a slot of a batch are BIT IDENTICAL to
the outputs of the single run of the same picture (max|diff| = 0).

The NPU is NOT bit exact under batching: the quantisation points of the qdq
model depend on the shape of the tensor.  The measured effect on a real
picture (data/bus.jpg):

  - the class scores: the max difference is 0.02 (they are stable),
  - the box coordinates: 1 to 8 pixels in the 640 space,
  - the detections themselves are NOT affected: the same objects are found,
    with an IoU above 0.94 and the same class.

USAGE
-----
    mkbatch.py <in.onnx> <out.onnx> <B>

    # the batch of the folder of the models, in one command:
    for m in models/*.onnx; do
        B=5
        python3 mkbatch.py "$m" "${m%.onnx}_b${B}.onnx" $B
    done

The runtime finds the file by its name: the node looks for "<name>_b<B>.onnx"
when the file itself does not declare the batch (see vp_onnx_batch.h).
"""
import sys

import numpy as np
import onnx
from onnx import numpy_helper


def main(src, dst, B):
    m = onnx.load(src)
    g = m.graph
    inits = {i.name: i for i in g.initializer}

    # ---- 1. the input -------------------------------------------------------
    inp = g.input[0]
    d = inp.type.tensor_type.shape.dim
    old = d[0].dim_value
    d[0].dim_value = B
    print(f"  input {inp.name}: batch {old} -> {B}")

    # ---- 2. the Reshape targets --------------------------------------------
    n_reshape = 0
    for node in g.node:
        if node.op_type != "Reshape":
            continue
        for name in node.input:
            if name not in inits:
                continue
            arr = numpy_helper.to_array(inits[name])
            if arr.ndim >= 1 and arr.size >= 1 and arr.flat[0] == 1:
                new = arr.copy()
                new[0] = B
                # the -1 entries stay -1: the runtime infers the dimension.
                inits[name].CopyFrom(
                    numpy_helper.from_array(new.astype(arr.dtype), name))
                n_reshape += 1
                print(f"  Reshape target {name}: {arr.tolist()} -> {new.tolist()}")
    print(f"  {n_reshape} reshape target(s) patched")

    # ---- 3. the constants that carry a leading 1 axis ----------------------
    # NONE of them is tiled: the weights have their output channel on axis 0
    # (not the batch) and the spatial constants ([1,2,8400] grids) rely on
    # the broadcast against the batch axis.  Tiling them would break the
    # graph.

    # ---- 4. the shape of every value_info ----------------------------------
    n_vi = 0
    for vi in list(g.value_info) + list(g.output):
        dims = vi.type.tensor_type.shape.dim
        if len(dims) >= 1 and dims[0].dim_value == 1:
            dims[0].dim_value = B
            n_vi += 1
    print(f"  {n_vi} value shape(s) patched")

    onnx.checker.check_model(m)
    onnx.save(m, dst)
    print(f"  wrote {dst}")


if __name__ == "__main__":
    if len(sys.argv) != 4:
        print(__doc__)
        sys.exit(1)
    main(sys.argv[1], sys.argv[2], int(sys.argv[3]))
