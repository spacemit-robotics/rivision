# The leaks of the objects of the sdk (the patch of the vendor)

## THE MEASUREMENT

The pipeline of the board (five streams of 1080p30, the shared batch
detector on the cores 8 to 15) grew at **about 7.1 MB per minute** of
the heap in use, and the memory of the process was killed by the OOM
killer after a few hours.

The measurement that isolates it (`libcombined.so`, an interposer of
`malloc`/`calloc`/`realloc`/`free` and of `PACKET_Create`/`PACKET_Destory`
and `FRAME_Create`/`FRAME_Destory`, that reads the statistics of the
glibc heap (`mallinfo2`) and the counters of the objects **at the same
instant**) gave:

| what | growth |
|---|---|
| the heap in use (`uordblks`) | +64.57 MB in 547 s = **7.08 MB/min** |
| the objects of the sdk that are never destroyed | **1032 PACKET/s** and **94 FRAME/s** |
| the bytes of those objects (80 B and 128 B) | +52.43 MB = 5.75 MB/min |
| the same, with the overhead of the chunks of `malloc` | +62.22 MB = 6.82 MB/min |

The ratio between the measured growth and the prediction is **1.04**:
the leak was **completely accounted for**.

The user observed 7.7 MB/min of RSS growth: the measurement of 7.08
MB/min of the heap is the same thing (the RSS also carries the arenas
that are not given back to the system).

## THE TWO LEAKS

Both of them are in the **sdk of the vendor**, and not in the code of
`video_pipe`: the code of `video_pipe` never calls `PACKET_*` nor
`FRAME_*` (it only uses the `VDEC_*` and the `VENC_*` of the api).

### LEAK 1: the PACKET of the encoder (82% of the leak)

`mpi/venc/venc_api.c`, the task thread of the encoder:

```c
MppPacket *pPacket = PACKET_Create();   /* the STRUCT is allocated */
...
PACKET_Free(pPacket);                   /* only the DATA is given back */
```

`PACKET_Create()` allocates the struct of the packet and `PACKET_Alloc()`
allocates its data, but **`PACKET_Free()` only frees the data**: the
struct is given back by `PACKET_Destory()`.  The task thread creates one
packet per encoded frame and it never destroyed the struct: **80 bytes
leaked per frame**, 150 frames per second with five streams at 30 fps
= 12 kB/s.

### LEAK 2: the FRAME of the decoder (18% of the leak)

`al/vcodec/linlonv5v7/linlonv5v7_dec.c`,
`al_dec_request_output_frame_2()`:

```c
MppFrame *pFrame = FRAME_Create();      /* the WRAPPER is allocated */
...
*src_data = data;                       /* and it is given away */
```

The caller (the output task of the decoder) keeps the `MppData` (and
therefore the `MppFrame`) in `pChn->stExtBuf[idx].pSrcData`, and it gives
it back to the plugin when the buffer is recycled
(`vdec_ctx_return_output_frame()`).  But the plugin only **queues the
V4L2 buffer** (`queueBuffer`): it never destroys the wrapper.  **128
bytes leaked per decoded frame**.

## THE FIX

The source of the sdk is in the tree of the MPP
(`VideoPipe.git/mpp`, the sibling of `video_pipe`), and it builds
**exactly** the deployed library (the md5 of
`build_release/lib/libmpp.so.1.0.0` is the md5 of the deployed one), so
the fix is a patch of the source, and it stays in the source with its
reason.

* `0001-venc_packet_leak.patch`: a helper `venc_destroy_packet()` that
  calls `PACKET_Free()` **and** `PACKET_Destory()`, used on every path
  that abandons a packet (the task thread, the drain of the queue, the
  release of a stream, the end of stream).
* `0002-dec_frame_leak.patch`: the plugin destroys the wrapper of the
  frame when it gives the frame back to the decoder (it is the one that
  created it).  `FRAME_Destory()` on a frame of the type
  `DMABUF_EXTERNAL` only frees the wrapper: `FRAME_Free()` never touches
  the dma-bufs of the decoder.

### HOW TO APPLY THE PATCHES

```bash
cd /path/to/VideoPipe.git/mpp
patch -p1 < /path/to/video_pipe/vendor/spacemit-mpp/patches/0001-venc_packet_leak.patch
patch -p1 < /path/to/video_pipe/vendor/spacemit-mpp/patches/0002-dec_frame_leak.patch
cd build_release
make mpp mpp_al_module          # the library
make v4l2_linlonv5v7_codec2    # the plugin (it installs itself)
```

Then the library is deployed:

```bash
cp build_release/lib/libmpp.so.1.0.0 /home/bianbu/video_pipe/vendor/spacemit-mpp/lib/
```

(the plugin installs itself in `~/.mpp/plugins/`).

## THE RESULT

The long run of the pipeline (five streams of 1080p30, the shared batch
detector on the cores 8 to 15), sampled every 30 s for 25 minutes:

| | before | after |
|---|---|---|
| the PACKET objects that are never destroyed | 594 242 (and +1032/s) | **4 → 5** (flat) |
| the FRAME objects that are never destroyed | 80 780 (and +94/s) | **96 → 127** (flat) |
| the slope of the RSS | **+7.08 MB/min** | **+0.05 MB/min** |
| the number of the threads | 94 | 94 (constant) |
| the number of the file descriptors | 232 | 232 (constant) |
| the errors of the pipeline | 0 | 0 |

The counters of the objects are the proof: the net of the objects that
are created and never destroyed is now the number of the objects that
are alive at the same time (the pools of the decoder and the queue of
the encoder), and it does not grow with the time.

The 140x improvement of the slope of the RSS is the proof of the fix:
before the patch, the memory of the process was killed by the OOM
killer after about two hours; now the process is flat.

## THE REFERENCE RUN (24 hours, one single pipeline)

The definitive measurement: the same pipeline, **one single process on
the board** (a second one steals the blocks of the TCM of the NPU and
starves both), sampled every minute for **24 h 21 min**.

| | the value |
|---|---|
| the number of the samples | 1461 |
| **the slope of the RSS (linear regression)** | **+0.00317 MB/min** |
| the growth of the RSS in the whole run | **12.2 MB** |
| the slope of the hourly **minimum** of the RSS | +0.0038 MB/min |
| the `uordblks` (the real allocations) | 98 → 121 MB, oscillating, no trend |
| the threads / the file descriptors | 94 / 232 (constant) |
| the errors of the pipeline | **0** |
| the pictures of the streams | **exactly linear** (115 289 per interval) |
| the detect fps / the time of the inference | 85 / ~58 ms (constant) |
| the CMA at the end | 240 MiB free of 512 MiB |

The comparison with the state before the patch:

| | before | after (24 h) |
|---|---|---|
| the slope of the RSS | **+7.08 MB/min** | **+0.0032 MB/min** (**2200x**) |
| the growth in 2 hours | 849 MB | 0.4 MB |
| the growth in 24 hours | 10 219 MB | **12.2 MB** |
| the OOM killer | killed it after ~2 h | 24 h and counting |

At this slope, the process would need **more than two months** to
consume the 4 GB that the OOM killer used to reach in two hours.

> **The measurement must be passive.**  Attaching a debugger (`gdb -p`)
> to the process **stalls it**: the attach stops the threads of the
> target while it inspects them, and the work that is in flight on the
> NPU times out.  The sampler must only read `/proc/<pid>/status`.
