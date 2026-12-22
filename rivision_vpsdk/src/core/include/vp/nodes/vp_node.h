#pragma once

#include <thread>
#include <queue>
#include <mutex>
#include <atomic>
#include <condition_variable>
#include <string>
#include <memory>
#include <chrono>

#include "vp/utils/vp_semaphore.h"
#include "vp/utils/vp_bounded_queue.h"
#include "vp/utils/vp_utils.h"
#include "vp/utils/logger/vp_logger.h"
#include "vp/nodes/vp_meta_publisher.h"
#include "vp/nodes/vp_check_mode.h"
#include "vp/objects/vp_control_meta.h"
#include "vp/objects/vp_frame_meta.h"
#include "vp/excepts/vp_invalid_calling_error.h"

namespace vp_nodes {
    // node type
    enum vp_node_type {
        SRC,  // src node, must not have input branchs
        DES,  // des node, must not have output branchs
        MID   // middle node, can have input and output branchs
    };

    // base class for all nodes
    class vp_node: public vp_meta_publisher, 
                    public vp_meta_subscriber, 
                    public std::enable_shared_from_this<vp_node> {
    private:
        // previous nodes
        std::vector<std::shared_ptr<vp_node>> pre_nodes;

        // handle thread
        std::thread handle_thread;
        // dispatch thread
        std::thread dispatch_thread;

    protected:
        // alive or not for node
        // it is set by the teardown and read by the run loops of the other
        // threads: atomic so that the check is not a data race.
        std::atomic<bool> alive{true};

        // by default we handle frame meta one by one, in some situations we need handle them batch by batch(such as vp_infer_node).
        // setting this member greater than 1 means the node will handle frame meta with batch, and vp_node::handle_frame_meta_by_batch(...) will be called other than vp_node::handle_frame_meta(...).
        // note: control meta is not allowed like above, only one by one supported.
        int frame_meta_handle_batch = 1;

        // cache input meta from previous nodes
        // the queue is bounded: when the node is slower than its producers,
        // the oldest frames are dropped instead of piling up until the
        // memory of the machine is exhausted. the control metas are never
        // dropped, they carry the commands of the pipeline.
        vp_utils::vp_bounded_queue<std::shared_ptr<vp_objects::vp_meta>> in_queue;
        // cache output meta to next nodes
        vp_utils::vp_bounded_queue<std::shared_ptr<vp_objects::vp_meta>> out_queue;

        // the maximum number of metas held by the input/output queues.
        // 0 means unbounded (the legacy behaviour).
        int in_queue_max_size = 8;
        int out_queue_max_size = 8;

        // true when the input queue keeps only the newest frame.
        bool keep_latest_only = false;

        // get meta from in_queue, handle meta and put them into out_queue looply.
        // we need re-implement(define how to create meta and put it into out_queue) in src nodes since they have no previous nodes. 
        virtual void handle_run();
        // get meta from out_queue and push them to next nodes looply.
        // we need re-implement(just do nothing) in des nodes since they have no next nodes. 
        virtual void dispatch_run();

        // define how to handle frame meta [one by one], ignored in src nodes.
        // return nullptr means do not push it to next nodes, such as des nodes which have no next nodes.
        virtual std::shared_ptr<vp_objects::vp_meta> handle_frame_meta(std::shared_ptr<vp_objects::vp_frame_meta> meta);
        // define how to handle control meta, ignored in src nodes. 
        // return nullptr means do not push it to next nodes, such as des nodes which have no next nodes.
        virtual std::shared_ptr<vp_objects::vp_meta> handle_control_meta(std::shared_ptr<vp_objects::vp_control_meta> meta);

        // define how to handle frame meta [batch by batch], ignored in src nodes.
        virtual void handle_frame_meta(const std::vector<std::shared_ptr<vp_objects::vp_frame_meta>>& meta_with_batch);

        // called by child classes after all resources have been initialized (in the last constructor of chain).
        void initialized();
        // called by child classes before all resources going to be destroyed (in the last destructor of chain)。
        virtual void deinitialized();

        // true when the threads of the node have been started. the flag
        // makes initialized() and deinitialized() idempotent: a class that
        // derives from a class which already called initialized() must not
        // start a second pair of threads.
        bool threads_started = false;

        // push meta to the back of out_queue, then it will be pushed to next nodes in order.
        // take care it's different from vp_node::push_meta(meta) which will push meta to next nodes directly.
        // the method can be called ONLY in handle thread inside node.
        void pendding_meta(std::shared_ptr<vp_objects::vp_meta> meta);

        // protected as it can't be instanstiated directly.
        vp_node(std::string node_name);
    public:
        virtual ~vp_node();
        // clear meaningful string, such as 'file_src_0' stands for file source node at channel 0.
        std::string node_name;

        // receive meta from previous nodes, 
        // we can hook(such as modifying meta) in child class but do not forget calling vp_node.meta_flow(...) followly.
        virtual void meta_flow(std::shared_ptr<vp_objects::vp_meta> meta) override;

        // retrive current node type
        virtual vp_node_type node_type();
        
        // detach myself from all previous nodes
        void detach();
        // detach myself from specific previous nodes
        void detach_from(std::vector<std::string> pre_node_names);
        // detach myself from all previous nodes AND the same action on all next nodes(recursively), can be used to split the whole pipeline into single nodes before process exits.
        void detach_recursively();
        // attach myself to previous nodes(can be a list)
        void attach_to(std::vector<std::shared_ptr<vp_node>> pre_nodes);

        // check the structure of the pipeline that this node belongs to.
        //
        // it walks the graph from the source nodes and throws
        // vp_invalid_pipeline_error when the pipe is broken: the pipe must
        // start with the source nodes and end with the destination ones,
        // the layers of the pipe must be regular (the next nodes of the
        // nodes of a layer are either all the same node or all distinct
        // nodes), and the graph must not have a cycle.
        //
        // the names of the nodes are checked too, but they do NOT throw: two
        // nodes with the same name are a mistake of the application, and
        // they do not break the pipe. the name is not the identity of a node
        // (the pointer is), and the table that was keyed by the name (the
        // trace table of vp_meta) is not active any more. the checker warns
        // about it instead.
        //
        // WHY IT IS NOT CALLED BY attach_to:
        //
        // a pipeline is built edge by edge: the node that is attached is
        // often not the last one of the pipe yet. checking the graph at
        // that moment would report a half built pipe as a broken one.
        //
        // the application calls it ONCE, when the pipeline is complete:
        //
        //     src->attach_to({...});
        //     det->attach_to({src});
        //     des->attach_to({det});
        //     des->check_pipeline();   // <- here the pipe is complete
        //
        // a broken pipeline is then reported when it is built, and not when
        // it misbehaves at run time.
        //
        // when the application builds SEVERAL pipelines (the multi camera
        // case), the check must see all of them at once: the nodes of one
        // pipeline do not reach the nodes of the others. the roots are the
        // source nodes of the pipelines:
        //
        //     des->check_pipeline({src_0, src_1, src_2});
        //
        // THE MODE:
        //
        // the check has two kinds of rules: the HARD CONSTRAINTS that the
        // runtime enforces (the sources, the sinks, the absence of cycle),
        // and the TOPOLOGY CONVENTIONS that only make the graph tidy (the
        // nodes of a layer have the same number of successors, and their
        // successors are all the same or all distinct).
        //
        // the STRICT mode turns the conventions into errors: it is the mode
        // of the contract checks. the LENIENT mode turns them into
        // warnings: it is the mode of a product, whose pipes are often not
        // tidy (a batch detector shared by some cameras and not by the
        // others) and that MUST start anyway.
        void check_pipeline(
            vp_nodes::vp_check_mode mode = vp_nodes::vp_check_mode::LENIENT) const;

        // check the structure of the pipelines that the given source nodes
        // start.
        //
        // it is the form that the applications with several pipelines must
        // use.
        //
        // THE SECOND ARGUMENT: the list of ALL the nodes of the application.
        //
        // it is OPTIONAL, and it is the way to catch the pipes that are
        // NOT WIRED: the checker compares the list with the nodes that the
        // roots reach, and the nodes that are left are the pipes that do
        // nothing, silently. it is the most common accident of a multi
        // camera product (the application builds 8 pipes and forgets one of
        // them in the list of the roots).
        static void check_pipeline(
            const std::vector<std::shared_ptr<vp_node>>& roots,
            vp_nodes::vp_check_mode mode = vp_nodes::vp_check_mode::LENIENT,
            const std::vector<std::shared_ptr<vp_node>>& all_nodes = {});

        // get next nodes
        std::vector<std::shared_ptr<vp_node>> next_nodes();

        // get the PREVIOUS nodes: the nodes this one subscribes to.
        //
        // WHY IT IS PUBLIC:
        //
        // the checker of the pipes needs it: the rule "a node that has no
        // previous node produces the frames, it must be a SRC node" can
        // only be checked against the REAL predecessors of the node, and
        // not against the degrees that are counted in the graph of the
        // roots: a node whose predecessor is not reachable from the roots
        // has a predecessor, and the pipe is cut, not a source.
        std::vector<std::shared_ptr<vp_node>> previous_nodes();

        // get description of node
        virtual std::string to_string();

        // the number of the frames dropped by this node since the last call.
        size_t dropped_frame_count() const;
        // set the maximum size of the input/output queues of this node.
        // 0 means unbounded.
        void set_queue_max_size(int max_size);
        // keep only the newest frame in the input queue.
        //
        // a node that is slower than its producer (an inference for instance)
        // accumulates a backlog of frames in its input queue. the backlog
        // delays the results: a detector that is 5 frames behind the picture
        // it is supposed to annotate draws its boxes 5 frames late.
        //
        // when the mode is enabled, the frames that pile up are dropped as
        // soon as a newer one arrives: the node always works on the most
        // recent frame and the results are as fresh as possible. it is the
        // right behaviour for a live pipeline: a late result is worthless.
        //
        // it must be enabled on the nodes that feed the inference nodes.
        void set_keep_latest_only(bool enable);
        // true when the node keeps only the newest frame.
        bool keeps_latest_only() const { return keep_latest_only; }
        // tell the queue whether an item may be dropped. the default policy
        // keeps the control metas (they carry the commands of the pipeline)
        // and drops the frame metas.
        void set_drop_predicate(std::function<bool(const std::shared_ptr<vp_objects::vp_meta>&)> predicate);
    };

}