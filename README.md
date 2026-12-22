# rivision

The product family of RiVision: the distributed video analytics platform of
the SpacemiT K3, and the SDK that the video pipelines of the products are
built on.

Each subdirectory is a **product**: it has its own licence, its own version,
its own build entry point and its own README. Nothing at this root is built.

| Product | What it is | Version | Licence |
|---|---|---|---|
| [`rivision_video_rag/`](rivision_video_rag/) | the distributed video RAG platform: Hub + Worker, video ingestion (GB28181 / RTSP / ONVIF), hybrid search (SQLite FTS5 + Qdrant, fused with RRF), the alert engine, the VLM analysis, and the Vue 3 web console | 0.1.0 | Apache-2.0 |
| [`rivision_vpsdk/`](rivision_vpsdk/) | the video pipeline SDK: the multi-camera multi-model inference pipeline on the K3 NPU, the C++ library and its CMake package | 1.0.4 | MIT |

The two products are independent: the platform can be built and deployed
without the SDK, and the SDK can be consumed by any application. They share
the board and the model distribution of
<https://archive.spacemit.com/spacemit-ai/model_zoo/>.

## The layout

```
rivision/
├── rivision_video_rag/  # product: the video RAG platform (Makefile in build/)
└── rivision_vpsdk/      # product: the pipeline SDK (CMake)
```

A future product is a sibling directory with the same shape:
`rivision_edge/`, `rivision_one/`, ...

## The licences

The products do not all carry the same licence: read the `LICENSE` of the
directory of the product you use (`rivision_video_rag/` is Apache-2.0,
`rivision_vpsdk/` is MIT). The third party notices are in the `NOTICE` of the
platform and in `rivision_vpsdk/THIRD_PARTY_NOTICES.md`.

