# The layout of the product

Two trees are delivered, and they are not the same one:

1. **the source tree** (this repository): what a developer clones, builds
   and reads;
2. **the install tree** (`cmake --install`): what a third party integrates
   against.  It is 11 files, 1.9 MB, and it does not contain the engine's
   headers, the examples or the tests.

## 1. The source tree

```
video_pipe_sdk/
├── CMakeLists.txt              the build: the options, the vendored deps, the RUNPATH
├── LICENSE                     the licence of the SDK
├── THIRD_PARTY_NOTICES.md      the provenance and the licence of every vendored part
├── README.md                   what the SDK is, and how to run the first example
├── README.zh-CN.md             the same, in Chinese
├── CHANGELOG.md                the changes, "Keep a Changelog" format
├── CHANGELOG.zh-CN.md
├── AGENTS.md                   the conventions of the repository for an agent
│
├── include/vpsdk/              THE PUBLIC SURFACE: 7 headers, 3503 lines
│   ├── vpsdk.h                 the single header an application includes
│   ├── vpsdk_types.h           Box, Detection, FrameResult, CameraStatus, ...
│   ├── vpsdk_config.h          PipelineConfig, CameraConfig, ModelConfig, ...
│   ├── vpsdk_pipeline.h        Pipeline, the callbacks, TensorInput, OnDemandResult
│   ├── vpsdk_embedding.h       the embedding module: TextEmbedder, EmbeddingRecord
│   ├── vpsdk_export.h          VPSDK_API
│   └── vpsdk_version.h         the version macros
│
├── src/
│   ├── sdk/                    THE SDK ITSELF (3 files, 4920 lines)
│   │   ├── vpsdk_pipeline.cpp  Pipeline: the config, the graph, the life cycle
│   │   ├── vpsdk_embedding.cpp TextEmbedder: the tokenizer and the chunking
│   │   ├── vpsdk_profiles.cpp  the workload profiles
│   │   └── vpsdk_internal.h    the bridge between the two (not installed)
│   └── core/                   THE ENGINE: the copy of video_pipe
│       ├── include/vp/...      the internal headers (never installed)
│       └── src/...             the nodes, the scheduler, the media, the osd
│
├── examples/                   the samples of the API
│   ├── example_*.cpp           15 product samples: built with VPSDK_BUILD_EXAMPLES
│   └── CMakeLists.txt
│
│   (the harness of the board -- the check_*, verify_p*, probe_* and diag_*
│    programs -- is NOT part of the product: it reached internal classes,
│    needed the board models, and was never installed.  It is kept in the
│    history, and the properties that can be asserted without hardware now
│    live in tests/api and tests/unit.)
│
├── tests/
│   ├── unit/                   the engine and the SDK, with googletest
│   └── api/                    the contract of the public API and of the ABI
│
├── scripts/
│   ├── vpsdk_env.sh            the environment of the board
│   ├── run_examples_regression.sh
│   ├── vpsdk_watch.sh          the monitor of a running process
│   └── mkbatch.py              the batch-size generator of the models
│
├── cmake/
│   ├── vpsdk-config.cmake.in   the template of the package config
│   └── vpsdk.map               the ABI: only the vpsdk:: symbols of VPSDK_1.0
│
├── docs/
│   ├── API.md / API.zh-CN.md    the reference of the public API
│   ├── ARCHITECTURE.md         the layers, the graph, the scheduling
│   ├── INTEGRATION.md          the build, the deployment, the troubleshooting
│   ├── MULTIMODAL_SPEC.md       the embedding and multimodal contract
│   ├── RELEASE_READINESS.md    the ledger of the release audit
│   └── diagrams/               the topology figures (png, pptx and its pdf)
│
├── vendor/                     the dependencies, and what travels with them
│   ├── googletest/             build only, BSD-3-Clause
│   ├── spacemit-ort/           headers + libs, MIT (SpacemiT build)
│   ├── spacemit-mpp/           headers + patches, BSD-style (SpacemiT)
│   ├── spacemit-llama.cpp/     headers + the 4 runtime libs, MIT
│   └── spine-tcm/             header + lib, licence not declared
│
├── .github/workflows/ci.yml    the CI
└── .gitattributes             what a release archive leaves out
```

The contributor context (`AGENTS.md`, `.github/`) is in the
repository and **not** in a release archive: `.gitattributes` marks it
`export-ignore`, so `git archive` (the source of a release tarball) skips it.

### What is NOT in the source tree

- **the weights** (`*.onnx`, `*.gguf`, the archives of the zoo): they are the
  artefacts of a training, they have their own licence, and the examples
  take a path as an argument.  The exceptions are the tiny text assets (the
  labels, the CLIP vocabulary) and the classifier, which has no public URL:
  `models/model_zoo/` mirrors the SpacemiT zoo and `models/README.md` says
  which files are in the tree;
- **the build trees** (`build/`, `install/`, `out/`): they are generated,
  and they hold absolute paths of the machine that built them;
- **the logs, the core dumps and the secrets**: see `.gitignore`.

## 2. The install tree

`cmake --install build --prefix <prefix>` writes exactly this:

```
<prefix>/
├── include/vpsdk/
│   ├── vpsdk.h
│   ├── vpsdk_types.h
│   ├── vpsdk_config.h
│   ├── vpsdk_pipeline.h
│   ├── vpsdk_embedding.h
│   ├── vpsdk_export.h
│   └── vpsdk_version.h
├── include/vpsdk/internal/
│   └── vp_version.h            the version macro of the engine (the one exception)
└── lib/
    ├── libvpsdk.so -> libvpsdk.so.1            (symlink)
    ├── libvpsdk.so.1 -> libvpsdk.so.1.0.4      (symlink)
    ├── libvpsdk.so.1.0.4                       the library
    └── cmake/vpsdk/
        ├── vpsdk-config.cmake
        ├── vpsdk-config-version.cmake
        ├── vpsdk-targets.cmake
        └── vpsdk-targets-noconfig.cmake
```

**Nothing else is installed.** Not the examples, not the tests, not the
`vp/` headers of the engine, not the vendor libraries (the `RUNPATH` of the
library points at them at run time).

An application then writes:

```cmake
find_package(vpsdk 1.0 REQUIRED)
target_link_libraries(my_app PRIVATE vpsdk::vpsdk)
```

and includes `<vpsdk/vpsdk.h>`.

## 3. The switches of the build

| option | default | what it does |
|---|---|---|
| `VPSDK_BUILD_EXAMPLES` | ON | builds the 15 product samples of `examples/example_*` |
| `VPSDK_BUILD_TESTS` | OFF | builds `tests/unit` and `tests/api` |
| `VPSDK_WITH_MPP` | ON | the media SDK of SpacemiT (the decode and the encode) |
| `VPSDK_WITH_ONNXRUNTIME` | ON | the ONNX Runtime |
| `VPSDK_ORT_WITH_SPACEMIT` | ON | the NPU provider of SpacemiT |
| `VPSDK_WITH_FFMPEG` | OFF | the software encoder |

A **product** build is the default one plus the tests: the library, the
samples and nothing else.  A **release** runs the tests before the package
is made.
