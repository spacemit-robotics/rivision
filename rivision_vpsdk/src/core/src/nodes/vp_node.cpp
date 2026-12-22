
#include "vp/nodes/vp_node.h"
#include "vp/nodes/vp_pipe_checker.h"

#include <stdexcept>
#include <set>
#include <functional>

namespace vp_nodes {

    vp_node::vp_node(std::string node_name): node_name(node_name) {
        // the queues are bounded by default: the legacy behaviour (unbounded
        // queues) leads to an unbounded memory usage when a node is slower
        // than its producers, which is the normal case of a live pipeline
        // running an expensive inference.
        in_queue.set_max_size(in_queue_max_size);
        out_queue.set_max_size(out_queue_max_size);
        // the control metas carry the commands of the pipeline, they are
        // never dropped.
        in_queue.set_drop_predicate([](const std::shared_ptr<vp_objects::vp_meta>& meta) {
            return meta != nullptr && meta->meta_type == vp_objects::vp_meta_type::FRAME;
        });
        out_queue.set_drop_predicate([](const std::shared_ptr<vp_objects::vp_meta>& meta) {
            return meta != nullptr && meta->meta_type == vp_objects::vp_meta_type::FRAME;
        });
    }
    
    vp_node::~vp_node() {

    }

    // there is only one thread poping data from the in_queue, we don't use lock here when poping.
    // there is only one thread pushing data to the out_queue, we don't use lock here when pushing.
    void vp_node::handle_run() {
        // the name of the thread: it makes the cpu of a pipeline
        // ATTRIBUTABLE (the name is visible in "top -H" and in the output
        // of the perf tools).
        //
        // without it, every thread of the pipeline has the name of the
        // executable, and there is no way to tell which one consumes the
        // cpu.
        vp_utils::set_thread_name(node_name + "_hdl");
        // cache for batch handling if need
        std::vector<std::shared_ptr<vp_objects::vp_frame_meta>> frame_meta_batch_cache;
        while (alive) {
            // wait for producer, make sure in_queue is not empty.
            std::shared_ptr<vp_objects::vp_meta> in_meta;
            if (!this->in_queue.wait_pop(in_meta)) {
                // the queue has been closed.
                break;
            }

            VP_DEBUG(vp_utils::string_format("[%s] before handling meta, in_queue.size()==>%d", node_name.c_str(), in_queue.size()));

            // dead flag
            if (in_meta == nullptr) {
                continue;
            }

            std::shared_ptr<vp_objects::vp_meta> out_meta;
            auto batch_complete = false;

            // call handlers
            //
            // the handlers are wrapped: a node that throws (a device that
            // cannot allocate its buffers, a model that the engine refuses,
            // ...) must not take the whole process down. an uncaught
            // exception in a thread calls std::terminate, and the stream of
            // the pipeline dies with it.
            //
            // the frame that failed is dropped, the pipeline keeps running:
            // a stream without one frame is far better than no stream at all.
            try {
                if (in_meta->meta_type == vp_objects::vp_meta_type::CONTROL) {
                    auto meta_2_handle = std::dynamic_pointer_cast<vp_objects::vp_control_meta>(in_meta);
                    out_meta = this->handle_control_meta(meta_2_handle);
                }
                else if (in_meta->meta_type == vp_objects::vp_meta_type::FRAME) {
                    auto meta_2_handle = std::dynamic_pointer_cast<vp_objects::vp_frame_meta>(in_meta);
                    // one by one
                    if (frame_meta_handle_batch == 1) {
                        out_meta = this->handle_frame_meta(meta_2_handle);
                    }
                    else {
                        // batch by batch
                        frame_meta_batch_cache.push_back(meta_2_handle);
                        if (frame_meta_batch_cache.size() >= static_cast<size_t>(frame_meta_handle_batch)) {
                            // cache complete
                            this->handle_frame_meta(frame_meta_batch_cache);
                            batch_complete = true;
                        }
                        else {
                            // cache not complete, do nothing
                            VP_DEBUG(vp_utils::string_format("[%s] handle meta with batch, frame_meta_batch_cache.size()==>%d", node_name.c_str(), frame_meta_batch_cache.size()));
                        }
                    }
                }
                else {
                    throw std::runtime_error("invalid meta type!");
                }
            }
            catch (const std::exception& e) {
                VP_WARN(vp_utils::string_format("[%s] the handling of the meta failed: %s",
                                                node_name.c_str(), e.what()));
                // the batch is broken: it must not be published half decoded.
                frame_meta_batch_cache.clear();
                continue;
            }
            catch (...) {
                VP_WARN(vp_utils::string_format("[%s] the handling of the meta failed with an unknown error",
                                                node_name.c_str()));
                frame_meta_batch_cache.clear();
                continue;
            }
            VP_DEBUG(vp_utils::string_format("[%s] after handling meta, in_queue.size()==>%d", node_name.c_str(), in_queue.size()));

            // one by one mode
            // return nullptr means do not push it to next nodes(such as in des nodes).
            if (out_meta != nullptr && node_type() != vp_node_type::DES) {
                VP_DEBUG(vp_utils::string_format("[%s] before handling meta, out_queue.size()==>%d", node_name.c_str(), out_queue.size()));
                this->out_queue.push(out_meta);

                VP_DEBUG(vp_utils::string_format("[%s] after handling meta, out_queue.size()==>%d", node_name.c_str(), out_queue.size()));
            }

            // batch by batch mode
            if (batch_complete && node_type() != vp_node_type::DES) {
                // push to out_queue one by one
                for (auto& i: frame_meta_batch_cache) {
                    VP_DEBUG(vp_utils::string_format("[%s] before handling meta, out_queue.size()==>%d", node_name.c_str(), out_queue.size()));
                    this->out_queue.push(i);

                    VP_DEBUG(vp_utils::string_format("[%s] after handling meta, out_queue.size()==>%d", node_name.c_str(), out_queue.size()));
                }
                // clean cache for the next batch
                frame_meta_batch_cache.clear();
            }
        }
        // send dead flag for dispatch_thread
        this->out_queue.close();
    }

    // there is only one thread poping from the out_queue, we don't use lock here when poping.
    void vp_node::dispatch_run() {
        vp_utils::set_thread_name(node_name + "_out");
        while (alive) {
            // wait for producer, make sure out_queue is not empty.
            std::shared_ptr<vp_objects::vp_meta> out_meta;
            if (!this->out_queue.wait_pop(out_meta)) {
                // the queue has been closed.
                break;
            }

            VP_DEBUG(vp_utils::string_format("[%s] before dispatching meta, out_queue.size()==>%d", node_name.c_str(), out_queue.size()));
            // dead flag
            if (out_meta == nullptr) {
                continue;
            }

            // leaving hooker activated if need

            // do something..
            this->push_meta(out_meta);
            VP_DEBUG(vp_utils::string_format("[%s] after dispatching meta, out_queue.size()==>%d", node_name.c_str(), out_queue.size()));
        }
    }

    std::shared_ptr<vp_objects::vp_meta> vp_node::handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta) {
        return meta;
    }

    std::shared_ptr<vp_objects::vp_meta> vp_node::handle_control_meta(std::shared_ptr<vp_objects::vp_control_meta> meta) {
        return meta;
    }

    void vp_node::handle_frame_meta([[maybe_unused]] const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& meta_with_batch) {
        
    }

    void vp_node::meta_flow(std::shared_ptr<vp_objects::vp_meta> meta) {
        if (meta == nullptr) {
            return;
        }

        VP_DEBUG(vp_utils::string_format("[%s] before meta flow, in_queue.size()==>%d", node_name.c_str(), in_queue.size()));

        // the queue is bounded: the oldest frames are dropped when it is
        // full, so a slow node never accumulates an unbounded backlog.
        this->in_queue.push(meta);

        // the node only cares about the most recent frame: the frames that
        // piled up while it was busy are dropped right away. it keeps the
        // latency of the results low.
        if (keep_latest_only) {
            this->in_queue.drop_all_but_last();
        }

        VP_DEBUG(vp_utils::string_format("[%s] after meta flow, in_queue.size()==>%d", node_name.c_str(), in_queue.size()));
    }

    void vp_node::detach() {
        for(auto i : this->pre_nodes) {
            i->remove_subscriber(shared_from_this());
        }
        this->pre_nodes.clear();
    }

    void vp_node::detach_from(std::vector<std::string> pre_node_names) {
        for (auto i = this->pre_nodes.begin(); i != this->pre_nodes.end();) {
            if (std::find(pre_node_names.begin(), pre_node_names.end(), (*i)->node_name) != pre_node_names.end()) {
                (*i)->remove_subscriber(shared_from_this());
                i = this->pre_nodes.erase(i);
            }
            else {
                i++;
            }
        }
    }

    void vp_node::detach_recursively() {
        detach();
        auto nodes = next_nodes();
        for (auto& n: nodes) {
            n->detach_recursively();
        }

        // ----------------------------------------------------------------
        // THE SUBSCRIBERS ARE RELEASED TOO (the defect F-32).
        // ----------------------------------------------------------------
        //
        // WHY:
        //
        // the list of the subscribers holds a SHARED POINTER on every node
        // that this node pushes to.  the walk above detaches the SUBSCRIBERS
        // from THEIR predecessors, but it never removes them from the list
        // of THIS node: the source of a camera therefore kept the detector
        // alive.
        //
        // the consequence was MEASURED on the board:
        //
        //   - the destructor of the detector was NEVER called for a pipeline
        //     that was stopped without ever running,
        //   - the release_user() that gives the use of the model back was
        //     therefore NEVER called,
        //   - the refcount of the model never came back to zero,
        //   - the session of the npu was therefore NEVER shut down, and its
        //     QUIESCENCE (the wait for the work that the provider of the npu
        //     has enqueued) was NEVER done,
        //   - and the session was destroyed by the vendor at the EXIT of the
        //     process, while the threads of the provider could still be
        //     EXECUTING a kernel into the memory of the npu:
        //
        //       Program terminated with signal SIGSEGV
        //       #0  mlir::speir::spekernel::ime2::spe_mmt4d_quantize<...>
        //           from libspacemit_ep.so.2.0.2
        //
        // the crash was INTERMITTENT (4 runs out of 10 died), and it
        // happened AFTER all the checks of the program had passed: it was
        // the teardown of the process that died.
        //
        // the list is cleared HERE, and not in the destructor of the node:
        // the node can be destroyed while it is still wired, and the
        // subscribers would then be destroyed with it, while their own
        // threads are still running.
        {
            std::lock_guard<std::mutex> guard(this->subscribers_lock);
            this->subscribers.clear();
        }
    }

    void vp_node::attach_to(std::vector<std::shared_ptr<vp_node>> pre_nodes) {
        // can not attach src node to any previous nodes
        if (this->node_type() == vp_node_type::SRC) {
            throw vp_excepts::vp_invalid_calling_error("SRC nodes must not have any previous nodes!");
        }
        // can not attach any nodes to des node
        for(auto i : pre_nodes) {
            if (i->node_type() == vp_node_type::DES) {
                throw vp_excepts::vp_invalid_calling_error("DES nodes must not have any next nodes!");
            }
            i->add_subscriber(shared_from_this());
            this->pre_nodes.push_back(i);
        }
    }

    // walk the graph from the source nodes and check its structure.
    void vp_node::check_pipeline(vp_nodes::vp_check_mode mode) const {
        // the source nodes of the graph: the nodes that have no previous
        // node. the graph is walked from them, so that every node is
        // visited exactly once.
        std::vector<std::shared_ptr<vp_node>> src_nodes;
        {
            // THE SOURCE IS COLLECTED ONCE.
            //
            // WHY:
            //
            // the graph is walked UP, from this node to the sources. a node
            // can be reached by SEVERAL paths: the diamond (src -> det ->
            // {osd_a, osd_b} -> des) is reached twice, once by each branch,
            // and the two branches share the same source. without the set,
            // the source is collected TWICE, and the checker then sees two
            // nodes with the same name and reports a duplicated name: a
            // legal pipe is refused.
            //
            // the set holds the NODES (not their names): two nodes of the
            // same name are two different nodes, and the checker is the one
            // that decides whether their names collide.
            std::set<std::shared_ptr<vp_node>> visited;
            std::function<void(const std::shared_ptr<vp_node>&)> collect =
                [&](const std::shared_ptr<vp_node>& n) {
                    if (n == nullptr) {
                        return;
                    }
                    // the node was already walked: it is a diamond, not a
                    // cycle. the cycle is detected by the checker itself.
                    if (!visited.insert(n).second) {
                        return;
                    }
                    if (n->pre_nodes.empty()) {
                        src_nodes.push_back(n);
                        return;
                    }
                    for (auto& p : n->pre_nodes) {
                        collect(p);
                    }
                };
            collect(std::const_pointer_cast<vp_node>(shared_from_this()));
        }

        // the checker knows the structure of the pipe, it throws when it is
        // broken.
        //
        // it is a header only class: it is included here, and the .cpp of
        // the node does not depend on it.
        //
        // the mode decides what happens with the topology conventions: they
        // are errors in the STRICT mode, and warnings in the LENIENT mode.
        vp_pipe_checker checker(false, mode);
        checker(src_nodes);
        if (mode == vp_check_mode::LENIENT) {
            VP_INFO(checker.report());
        }
    }    // check the structure of the pipelines that the given nodes belong to.
    //
    // the roots are the SOURCE nodes of the pipelines: the checker walks
    // the graph from them.
    //
    // WHY THE ROOTS ARE GIVEN AND NOT FOUND:
    //
    // a node can only walk the graph that reaches it. when an application
    // builds several pipelines (the multi camera case), the nodes of one of
    // them do not reach the nodes of the others, so a check that started
    // from a single node would miss the duplicated names between the
    // pipelines.
    void vp_node::check_pipeline(const std::vector<std::shared_ptr<vp_node>>& roots,
                                 vp_nodes::vp_check_mode mode,
                                 const std::vector<std::shared_ptr<vp_node>>& all_nodes) {
        // the checker knows the structure of the pipes, it throws when one
        // of them is broken.
        //
        // it is a header only class: it is included here, and the .cpp of
        // the node does not depend on it.
        //
        // THE MODE:
        //
        // the HARD CONSTRAINTS (the sources, the sinks, the absence of
        // cycle) throw in both modes: they are the rules that the runtime
        // enforces, and a pipe that breaks them does not work.
        //
        // the TOPOLOGY CONVENTIONS (the tidy layers) throw only in the
        // STRICT mode. in the LENIENT mode they are warnings: the pipe
        // still works, and the report says what was built.
        vp_pipe_checker checker(false, mode);
        checker(roots, all_nodes);
        if (mode == vp_check_mode::LENIENT) {
            // the report is the description of what was built: it is the
            // answer to the question of the operator.
            VP_INFO(checker.report());
        }
    }

    void vp_node::initialized() {
        // the flag makes the call idempotent: a derived class whose base
        // class already started the threads must not start them again.
        if (threads_started) {
            return;
        }
        threads_started = true;
        // start threads since all resources have been initialized
        this->handle_thread = std::thread(&vp_node::handle_run, this);
        this->dispatch_thread = std::thread(&vp_node::dispatch_run, this);
    }

    void vp_node::deinitialized() {
        // the flag makes the call idempotent: the derived destructors and
        // the base destructor may both call it.
        if (!threads_started) {
            return;
        }
        threads_started = false;
        // send dead flag
        alive = false;
        // close the queues: the threads waiting on them are woken up and exit.
        this->in_queue.close();
        this->out_queue.close();
        // wait for threads exits in vp_node
        if (handle_thread.joinable()) {
            handle_thread.join();
        }
        if (dispatch_thread.joinable()) {
            dispatch_thread.join();
        }
    }

    vp_node_type vp_node::node_type() {
        // return vp_node_type::MID by default
        // need override in child class
        return vp_node_type::MID;
    }

    std::vector<std::shared_ptr<vp_node>> vp_node::next_nodes() {
        std::vector<std::shared_ptr<vp_node>> next_nodes;
        std::lock_guard<std::mutex> guard(this->subscribers_lock);
        for(auto & i: this->subscribers) {
            next_nodes.push_back(std::dynamic_pointer_cast<vp_node>(i));
        }
        return next_nodes;
    }

    std::vector<std::shared_ptr<vp_node>> vp_node::previous_nodes() {
        // no lock: the predecessors are wired when the pipe is built, and
        // the build is done by the application, before the pipe starts.
        return this->pre_nodes;
    }

    std::string vp_node::to_string() {
        // return node_name by default
        return node_name;
    }

    void vp_node::pendding_meta(std::shared_ptr<vp_objects::vp_meta> meta) {
        this->out_queue.push(meta);
    }

    size_t vp_node::dropped_frame_count() const {
        return in_queue.dropped_count() + out_queue.dropped_count();
    }

    void vp_node::set_queue_max_size(int max_size) {
        in_queue_max_size = max_size;
        out_queue_max_size = max_size;
        in_queue.set_max_size(max_size);
        out_queue.set_max_size(max_size);
    }

    void vp_node::set_drop_predicate(std::function<bool(const std::shared_ptr<vp_objects::vp_meta>&)> predicate) {
        in_queue.set_drop_predicate(predicate);
        out_queue.set_drop_predicate(predicate);
    }

    void vp_node::set_keep_latest_only(bool enable) {
        keep_latest_only = enable;
    }
}