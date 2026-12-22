#pragma once

/*
* ############################################################################
* vp_check_mode
* ############################################################################
*
* it tells the pipe checker how it must treat the TOPOLOGY CONVENTIONS (the
* rules that only make the graph tidy: the nodes of a layer have the same
* number of successors, and their successors are all the same or all
* distinct).
*
* WHY IT IS IN ITS OWN HEADER:
*
* the checker (vp_pipe_checker) needs the header of the nodes (it walks a
* graph of nodes), and the header of the nodes needs the mode (the
* application chooses it when it calls check_pipeline). putting the mode in
* the checker would make the two headers include each other.
*
* THE TWO MODES:
*
*   STRICT: the conventions are errors. the checker throws. it is the mode
*     of the CONTRACT CHECKS (the continuous integration), where a broken
*     convention must be seen as a failure.
*
*   LENIENT: the conventions are warnings. the checker warns and describes
*     the topology in a report. it is the mode of the PRODUCT: a pipe that
*     is not tidy still works (the dispatcher pushes every frame to every
*     subscriber), and the product must start.
*
* WHY THE PRODUCT NEEDS THE LENIENT MODE:
*
* the conventions REFUSE the pipe that a multi camera product wants:
*
*   src0 ---+
*   src1 ---+--> det_shared ---> des0
*   src2 ---+         (a batch detector shared by 3 cameras)
*   src3 ---+--> det_own0  ---> des1
*   src4 ---+--> det_own1  ---> des2
*
* the successors of the first layer are neither all the same nor all
* distinct. but that pipe is exactly the one that makes the npu fast: the
* single session with a batch of 5 reached 87% of the ai cores on the
* board, against 58% for the five separate sessions.
*
* ############################################################################
*/

namespace vp_nodes {
    // how the pipe checker treats the topology conventions.
    enum class vp_check_mode {
        // the conventions are errors: the checker throws.
        STRICT,
        // the conventions are warnings: the checker warns and reports.
        LENIENT
    };
}
