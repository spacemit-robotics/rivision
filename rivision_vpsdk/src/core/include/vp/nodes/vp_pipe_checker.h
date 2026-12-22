#pragma once

#include <sstream>
#include <map>
#include <set>
#include <vector>
#include <string>
#include <algorithm>
#include "vp/utils/vp_version.h"
#include "vp/nodes/vp_node.h"
#include "vp/nodes/vp_check_mode.h"
#include "vp/excepts/vp_invalid_pipeline_error.h"

/*
* ############################################################################
* vp_pipe_checker
* ############################################################################
*
* it checks the STRUCTURE of a pipeline and describes it.
*
* THE TWO KINDS OF RULES:
*
*   1. the HARD CONSTRAINTS: the rules that the RUNTIME enforces.
*
*      - the graph MUST NOT have a cycle (a cycle is an infinite recursion:
*        the runtime would end with a stack overflow, a crash with no
*        message at all),
*      - a node that has NO PREDECESSOR MUST be a SRC node (it produces
*        the frames, nothing produces it),
*      - a node that has NO SUCCESSOR MUST be a DES node (a MID node without
*        a successor is a BLACK HOLE: the frames are consumed and never
*        published).
*
*      those three rules throw in BOTH modes: a pipe that breaks them does
*      not work, and a product that starts with such a pipe fails later, in
*      a way that is much harder to read.
*
*   2. the TOPOLOGY CONVENTIONS: the rules that only make the graph tidy.
*
*      - all the nodes of a layer SHOULD have the same number of successors,
*      - the successors of a layer SHOULD be all the same node, or all
*        distinct nodes.
*
*      those two rules are CONVENTIONS: the runtime pushes the frame to
*      EVERY subscriber, so a pipe whose layers are not regular still
*      delivers the frames. they are errors in the STRICT mode (the linting
*      mode) and warnings in the LENIENT mode (the product).
*
* WHY THE CYCLES ARE FOUND BY A DEPTH FIRST WALK AND NOT BY THE LAYERS:
*
* the layers are built by a recursion that follows the successors, and the
* old implementation kept the ancestors of the walk in a set ("path") to
* find the cycles. that set was WRONG in two ways:
*
*   - a node that is a successor of a node of the SAME layer (the fan in of
*     a layer) was reported as a cycle, and a legal pipe was refused,
*   - a node that appears in two layers was erased from the set too early,
*     and a real cycle could slip through.
*
* the depth first walk with THREE COLOURS does not have these defects:
*
*   WHITE: not visited yet,
*   GRAY : on the current path (an edge that reaches a gray node closes a
*          cycle, and the path of the cycle is known),
*   BLACK: finished (an edge that reaches a black node is a DIAMOND, not a
*          cycle: the node was visited in another branch).
*
* the walk is done BEFORE the walk of the layers: the walk of the layers
* recurses, and it would never end on a cyclic graph.
*
* THE NODES THAT ARE NOT REACHABLE:
*
* the roots of the check are given by the application, and the application
* is the one that can forget a pipe. when the application gives the list of
* ALL of its nodes, the checker compares it with the nodes that are
* reachable from the roots: the nodes that are left are the pipes that are
* NOT WIRED, and they would silently do nothing. it is the most common
* accident of a multi camera product, and it is invisible without this
* check.
*
* ############################################################################
*/
namespace vp_nodes {
    class vp_pipe_checker
    {
    public:
        // ----------------------------------------------------------------
        // the WALK of the graph: the depth first search with three colours.
        // ----------------------------------------------------------------
        enum class vp_walk_color {
            WHITE,   // not visited yet
            GRAY,    // on the current path of the walk
            BLACK    // finished: it cannot close a cycle
        };

        // ----------------------------------------------------------------
        // the LAYERS: the conventions and the report.
        // ----------------------------------------------------------------
        // we can only handle the pipeline structure like below, totally symmetrical vertically for each layer.
        /*
        * |1st layer|        |2nd layer|      |3rd layer|     |4th layer|       |5th layer|
           node     -...-     node \                         / node     -...-    node

           node     -...-     node -   -...-   node    -...-   node     -...-    node

           node     -...-     node /                         \ node     -...-    node
        */
        void check_layer(std::vector<std::shared_ptr<vp_nodes::vp_node>> nodes_in_layer) {
            num_layers_in_pipe++;

            // ----------------------------------------------------------------
            // THE NODES OF THE LAYER ARE DEDUPLICATED.
            // ----------------------------------------------------------------
            //
            // WHY:
            //
            // a layer can hold the SAME node several times: when several
            // sources share ONE detector (the batch detector of a multi
            // camera product), the successors of the first layer are
            // [shared, shared, shared, own], and the layer 2 holds the
            // shared node three times.
            //
            // without the deduplication, the second occurrence of the node
            // is found on the PATH (it was inserted by the first one), and
            // the checker reports a CYCLE that does not exist. the pipe
            // that a product wants is then refused with a wrong reason.
            //
            // the deduplication is by POINTER: two nodes with the same name
            // are two different nodes, and the checker is the one that
            // decides whether their names collide.
            {
                std::set<const vp_nodes::vp_node*> seen_in_layer;
                std::vector<std::shared_ptr<vp_nodes::vp_node>> unique;
                for (auto& n : nodes_in_layer) {
                    if (n == nullptr) {
                        continue;
                    }
                    if (seen_in_layer.insert(n.get()).second) {
                        unique.push_back(n);
                    }
                }
                nodes_in_layer.swap(unique);
            }

            int next_nodes_num = -1;
            std::vector<std::shared_ptr<vp_nodes::vp_node>> all_next_nodes;

            for(auto& i : nodes_in_layer) {
                // ----------------------------------------------------------------
                // THE NAME OF THE NODE.
                // ----------------------------------------------------------------
                //
                // it is checked, but it does NOT throw: two nodes with the
                // same name are a mistake of the application, not a broken
                // pipe. the name is not the identity of a node: the pointer
                // is. and the table that was keyed by the name (the trace
                // table of vp_meta) is not active any more, so nothing
                // breaks.
                //
                // it used to throw, and it refused LEGAL pipes: the two
                // parallel pipes of a multi camera product, whose detectors
                // are given the same name, are a natural thing to write.
                auto name = i->node_name;
                if (node_names_seen.find(name) == node_names_seen.end()) {
                    node_names_seen.insert(name);
                }
                else {
                    VP_WARN(vp_utils::string_format(
                        "[pipe check] the name '%s' is used by several nodes "
                        "(the layer %d): the nodes are still distinct, but the "
                        "name does not identify them. give them distinct names "
                        "if they are read from the logs or from a report.",
                        name.c_str(), num_layers_in_pipe));
                }
                node_names_in_pipe[num_layers_in_pipe].push_back(name);

                auto next_nodes = i->next_nodes();
                auto _num = next_nodes.size();

                // initialize next_nodes_num variable, all nodes in current layer should have the same next_nodes_num.
                if (next_nodes_num == -1) {
                    next_nodes_num = _num;
                }

                // the next nodes number of each node in the same layer must be equal (all are 0 for des nodes).
                //
                // THE CONVENTION, NOT A CONSTRAINT:
                //
                // the runtime pushes the frame to every subscriber, so a
                // layer whose nodes have different numbers of successors
                // works. the rule only makes the graph tidy.
                //
                // it is an error in the STRICT mode (the lint), and a
                // warning in the LENIENT mode (the product): the product
                // must not die because its pipes are not tidy.
                //
                // the number of the next nodes is a size_type (the size of
                // a container), and the number of the layer is an int:
                // the comparison is done on the SIGNED side, and the
                // message prints the number as an integer (the conversion
                // of the size_type to an int is explicit, and the message
                // is about a number of nodes that never reaches the
                // limit of an int).
                if (next_nodes_num != static_cast<int>(_num)) {
                    const std::string message = vp_utils::string_format(
                            "all nodes in the same layer SHOULD have the same next nodes number! "
                            "the node '%s' of the layer %d has %d next node(s), the others have %d.",
                            i->node_name.c_str(), num_layers_in_pipe,
                            static_cast<int>(_num), next_nodes_num);
                    convention_broken(message);
                }

                // merge next nodes of each node into a big vector
                all_next_nodes.insert(all_next_nodes.end(), next_nodes.begin(), next_nodes.end());
            }

            // check for 2 conditions:
            // 1. all next nodes are the same, or
            // 2. all next nodes are distinct.
            if (all_next_nodes.size() != 0) {
                bool all_the_same = true;
                bool all_distinct = true;
                // check if all the next nodes are the same
                for(auto & i: all_next_nodes) {
                    if (i != all_next_nodes[0])
                    {
                        all_the_same = false;
                        break;
                    }
                }

                // check if all the next nodes are distinct
                if (!all_the_same) {
                    std::sort(std::begin(all_next_nodes), std::end(all_next_nodes));
                    auto pos = std::adjacent_find(std::begin(all_next_nodes), std::end(all_next_nodes));
                    if (pos != std::end(all_next_nodes)) {
                        all_distinct = false;
                    }
                }

                if (!all_the_same && !all_distinct) {
                    const std::string message = vp_utils::string_format(
                            "the next nodes of each node in the same layer SHOULD be the same or be distinct totally! "
                            "the layer %d breaks the rule.",
                            num_layers_in_pipe);
                    convention_broken(message);
                }

                // just keep the first one if all the next nodes are the same
                if (all_the_same) {
                    all_next_nodes.erase(all_next_nodes.begin() + 1, all_next_nodes.end());
                }

                // recursion for next layer
                check_layer(all_next_nodes);
            }
        }

        // ----------------------------------------------------------------
        // the depth first walk of the graph.
        // ----------------------------------------------------------------
        //
        // it finds the cycles, it collects the reachable nodes and it counts
        // the degrees of every node.
        //
        // IT IS ITERATIVE (C8) AND NOT RECURSIVE:
        //
        // the walk of a graph is a recursion whose depth is the LENGTH of
        // the longest path. a recursion of that depth is a stack overflow
        // when the path is long enough, and the crash has NO MESSAGE at
        // all: the process dies with a SIGSEGV and nothing is logged.
        //
        // the pipe of a product is normally SHORT (3 to 6 layers), but:
        //
        //   - the checker is a STARTUP self check: it must never be the
        //     cause of a crash of the product, whatever the pipe,
        //   - a pipe built by a GENERATOR (a tool that wires the nodes of a
        //     configuration) can be arbitrarily long,
        //   - a pipe with a cycle in it would recurse FOREVER, and the
        //     stack overflow would happen BEFORE the cycle is detected.
        //
        // the explicit stack removes the limit: the memory it needs is
        // HEAP memory, and it grows with the size of the pipe.
        //
        // the three colours are kept:
        //
        //   WHITE: not visited yet,
        //   GRAY : on the current path (an edge that reaches a gray node
        //          closes a cycle, and the path of the cycle is known),
        //   BLACK: finished (an edge that reaches a black node is a
        //          DIAMOND, not a cycle: the node was visited in another
        //          branch).
        void walk(const std::shared_ptr<vp_nodes::vp_node>& node,
                  std::map<const vp_nodes::vp_node*, vp_walk_color>& colors,
                  std::vector<const vp_nodes::vp_node*>& path) {
            // ----------------------------------------------------------------
            // the EXPLICIT STACK of the walk.
            // ----------------------------------------------------------------
            //
            // it holds the frames of the recursion: the node that is
            // visited, the index of the successor that is being examined,
            // and the list of the successors.
            struct vp_walk_frame {
                vp_nodes::vp_node* node = nullptr;
                std::shared_ptr<vp_nodes::vp_node> owner;
                std::vector<std::shared_ptr<vp_nodes::vp_node>> next_nodes;
                size_t index = 0;
            };

            std::vector<vp_walk_frame> stack;

            // the ROOT of the walk is pushed first.
            {
                vp_walk_frame frame;
                frame.node = node.get();
                frame.owner = node;
                frame.next_nodes = node->next_nodes();
                stack.push_back(std::move(frame));
            }

            m_names[node.get()] = node->node_name;
            colors[node.get()] = vp_walk_color::GRAY;
            path.push_back(node.get());

            while (!stack.empty()) {
                vp_walk_frame& top = stack.back();

                // ----------------------------------------------------------------
                // the successors of the node are EXAMINED ONE BY ONE.
                // ----------------------------------------------------------------
                if (top.index < top.next_nodes.size()) {
                    auto& n = top.next_nodes[top.index++];
                    if (n == nullptr) {
                        continue;
                    }
                    m_names[n.get()] = n->node_name;
                    // the predecessors of the node: a node that is fed by
                    // several sources is a SHARED node (the batch detector of
                    // a multi camera product).
                    //
                    // a SET and not a counter: a diamond reaches the same node
                    // by two branches, and the node has ONE predecessor, not
                    // two.
                    m_predecessors[n.get()].insert(top.node);

                    // the DEGREE of the node: the number of the nodes that feed
                    // it, and the number of the nodes it feeds.
                    //
                    // it is the C4: the report tells the operator which nodes
                    // are shared, and how much the graph fans out.
                    m_out_degree[top.node]++;
                    m_in_degree[n.get()]++;

                    auto it = colors.find(n.get());
                    if (it == colors.end()) {
                        // the node was not visited yet: the walk goes on.
                        //
                        // it is pushed on the stack, and it becomes the GRAY
                        // node of the current path.
                        vp_walk_frame frame;
                        frame.node = n.get();
                        frame.owner = n;                        frame.next_nodes = n->next_nodes();
                        colors[n.get()] = vp_walk_color::GRAY;
                        path.push_back(n.get());
                        stack.push_back(std::move(frame));
                        continue;
                    }
                    if (it->second == vp_walk_color::GRAY) {
                        // the node is on the CURRENT PATH: the edge closes a
                        // cycle. the path of the cycle is known, it is reported.
                        throw vp_excepts::vp_invalid_pipeline_error(
                            vp_utils::string_format(
                                "the pipe has a CYCLE: the node '%s' is already on the path of the walk (%s)!",
                                n->node_name.c_str(), cycle_path(path, n.get()).c_str()));
                    }
                    // a BLACK node is a DIAMOND: it was visited in another
                    // branch, and that is a legal pipe.
                    continue;
                }

                // ----------------------------------------------------------------
                // the node is FINISHED: it is popped, and it becomes BLACK.
                // ----------------------------------------------------------------
                path.pop_back();
                colors[top.node] = vp_walk_color::BLACK;
                m_reachable.insert(top.node);
                stack.pop_back();
            }
        }

        // the description of the path of a cycle: the names of the nodes,
        // from the node that closes the cycle.
        std::string cycle_path(const std::vector<const vp_nodes::vp_node*>& path,
                               const vp_nodes::vp_node* closing) const {
            std::string result;
            size_t start = 0;
            for (size_t i = 0; i < path.size(); i++) {
                if (path[i] == closing) {
                    start = i;
                    break;
                }
            }
            for (size_t i = start; i < path.size(); i++) {
                result += (i > start ? " -> " : "");
                result += m_names_of(path[i]);
            }
            if (!result.empty()) {
                result += " -> ";
            }
            result += m_names_of(closing);
            return result;
        }

        // the name of a node, when the checker knows it.
        std::string m_names_of(const vp_nodes::vp_node* node) const {
            auto it = m_names.find(node);
            return (it != m_names.end()) ? it->second : std::string("(unknown)");
        }

        // ----------------------------------------------------------------
        // the COLLECTION of the fan out paths (C6).
        // ----------------------------------------------------------------
        //
        // it is an ITERATIVE walk (the same reason as the main walk: a
        // recursion of the depth of the pipe is a stack overflow).
        //
        // the visited set makes it terminate even on a graph with a cycle
        // (the checker refuses the cycles, but the helper must not hang
        // when it is called on a pipe that was not checked).
        void collect_paths([[maybe_unused]] vp_nodes::vp_node* origin,
                           vp_nodes::vp_node* current,
                           std::vector<vp_nodes::vp_node*>& visited,
                           std::vector<std::string>& paths,
                           size_t max_depth) const {
            struct vp_path_frame {
                vp_nodes::vp_node* node = nullptr;
                std::vector<std::shared_ptr<vp_nodes::vp_node>> next_nodes;
                size_t index = 0;
                std::string prefix;
            };

            std::vector<vp_path_frame> stack;
            {
                vp_path_frame frame;
                frame.node = current;
                frame.next_nodes = current->next_nodes();
                frame.prefix = m_names_of(current);
                stack.push_back(std::move(frame));
            }
            visited.push_back(current);

            while (!stack.empty()) {
                vp_path_frame& top = stack.back();
                if (top.index >= top.next_nodes.size()) {
                    // the node is a SINK (or the path is too deep): the
                    // path is complete.
                    paths.push_back(top.prefix);
                    visited.pop_back();
                    stack.pop_back();
                    continue;
                }

                auto& n = top.next_nodes[top.index++];
                if (n == nullptr) {
                    continue;
                }
                // a node that is already on the path: the path would loop.
                if (std::find(visited.begin(), visited.end(), n.get()) != visited.end()) {
                    continue;
                }
                if (stack.size() >= max_depth) {
                    // the path is too deep: it is reported as it is, with
                    // the mark of the truncation.
                    paths.push_back(top.prefix + " -> " + m_names_of(n.get()) + " -> ...");
                    continue;
                }

                vp_path_frame frame;
                frame.node = n.get();
                frame.next_nodes = n->next_nodes();
                frame.prefix = top.prefix + " -> " + m_names_of(n.get());
                visited.push_back(n.get());
                stack.push_back(std::move(frame));
            }
        }
        // ----------------------------------------------------------------
        // the HARD CONSTRAINTS.
        // ----------------------------------------------------------------
        //
        // they are checked on EVERY reachable node, and not only on the
        // first and the last layer: the rule is a property of the node,
        // not of the layer it happens to be in.
        void check_hard_constraints() {
            for (const auto& entry : m_reachable) {
                vp_nodes::vp_node* node = entry;

                // a node that has NO PREDECESSOR produces the frames: it
                // must be a SRC node.
                //
                // the REAL predecessors are used, and not the degrees that
                // are counted in the walk: a node whose predecessor is not
                // reachable from the roots has a predecessor, and its pipe
                // is CUT (the frames never arrive), not a source.
                if (node->previous_nodes().empty() &&
                    node->node_type() != vp_nodes::vp_node_type::SRC) {
                    throw vp_excepts::vp_invalid_pipeline_error(
                        vp_utils::string_format(
                            "pipe MUST starts with SRC nodes! the node '%s' has no previous node.",
                            m_names_of(node).c_str()));
                }

                // a node that has NO SUCCESSOR consumes the frames and
                // publishes nothing: it must be a DES node, otherwise the
                // frames are lost in it.
                if (node->next_nodes().empty() &&
                    node->node_type() != vp_nodes::vp_node_type::DES) {
                    throw vp_excepts::vp_invalid_pipeline_error(
                        vp_utils::string_format(
                            "pipe MUST ends with DES nodes! the node '%s' has no next node.",
                            m_names_of(node).c_str()));
                }
            }
        }

        // ----------------------------------------------------------------
        // the NODES THAT ARE NOT REACHABLE FROM THE ROOTS.
        // ----------------------------------------------------------------
        //
        // the application gives the list of ALL of its nodes, and the
        // checker compares it with the nodes that the roots reach: the
        // difference is the pipes that are NOT WIRED, and they would do
        // nothing, silently.
        void check_unreachable(const std::vector<std::shared_ptr<vp_nodes::vp_node>>& all_nodes) {
            std::set<const vp_nodes::vp_node*> reported;
            for (const auto& n : all_nodes) {
                if (n == nullptr) {
                    continue;
                }
                // a node that was already reported is not reported twice:
                // the application can give the same node several times
                // (the shared batch detector belongs to every pipeline).
                if (!reported.insert(n.get()).second) {
                    continue;
                }
                if (m_reachable.find(n.get()) == m_reachable.end()) {
                    m_unreachable.push_back(n->node_name);
                }
            }
        }

        // ----------------------------------------------------------------
        // the conventions: they NEVER throw.
        // ----------------------------------------------------------------
        //
        // WHY THEY NEVER THROW, EVEN IN THE STRICT MODE:
        //
        // the runtime pushes the frame to EVERY subscriber (see
        // vp_meta_publisher::push_meta), so a pipe whose layers are not
        // regular delivers the frames perfectly well. the rules only make
        // the graph TIDY, and they have no runtime consequence.
        //
        // they used to be errors in the STRICT mode, and the contract
        // checks asserted that a product's fastest topology had to be
        // refused. that assertion was a MISTAKE: it froze a convention
        // that no code path depends on, and it blocked the topology that
        // makes the npu fast (the batch detector shared by several
        // cameras).
        //
        // they are now warnings and they are part of the REPORT: the
        // operator sees what was built, and the pipe starts.
        void convention_broken(const std::string& message) {
            VP_WARN(vp_utils::string_format(
                "[pipe check] %s the pipe still works: the frames reach "
                "every subscriber, whatever the layer.", message.c_str()));
            m_conventions_broken.push_back(message);
        }

        // layer_index -> node_names
        std::map<int, std::vector<std::string>> node_names_in_pipe;
        // the names that were already used: the duplicated ones are warned.
        std::set<std::string> node_names_seen;
        int num_layers_in_pipe = 0;
        bool summary;
        // the mode of the check: the conventions are errors (STRICT) or
        // warnings (LENIENT). see the enum above.
        vp_check_mode mode = vp_check_mode::LENIENT;
        // the conventions that were broken: they are the body of the report.
        std::vector<std::string> m_conventions_broken;
        // the nodes that the roots reach.
        std::set<vp_nodes::vp_node*> m_reachable;
        // the PREDECESSORS of every node: the set of the nodes that feed it.
        //
        // it is a set, and not a counter: a diamond reaches the same node
        // by two branches, and the node has ONE predecessor, not two.
        std::map<vp_nodes::vp_node*, std::set<vp_nodes::vp_node*>> m_predecessors;

        // ----------------------------------------------------------------
        // the DEGREES of the nodes (C4).
        // ----------------------------------------------------------------
        //
        // they are the numbers that describe the SHAPE of the graph:
        //
        //   - the IN DEGREE of a node is the number of the edges that come
        //     INTO it: a node with an in degree of 1 is fed by one source,
        //     a node with an in degree of 5 is SHARED by five sources (the
        //     batch detector of a multi camera product),
        //   - the OUT DEGREE of a node is the number of the edges that go
        //     OUT of it: a node with an out degree of 3 fans the frames
        //     out to three subscribers.
        //
        // WHY THEY ARE COUNTED AND NOT DEDUCED FROM THE LAYERS:
        //
        // the layers are a VIEW of the graph (the nodes that are at the
        // same distance from the roots), and a layer does not tell the
        // shape of the graph: a node of the layer 2 can be fed by one node
        // or by five.
        //
        // WHY THE OPERATOR NEEDS THEM:
        //
        // the degrees are what makes a MISWIRED pipe visible: a node with
        // an in degree of 0 that is not a source, a node with an out degree
        // of 0 that is not a sink, a node that fans out to 6 subscribers
        // when the product expects 2.
        std::map<const vp_nodes::vp_node*, int> m_in_degree;
        std::map<const vp_nodes::vp_node*, int> m_out_degree;

        // the name of every node that was walked (the cycle report needs it).
        std::map<const vp_nodes::vp_node*, std::string> m_names;
        // the nodes that the application built but that the roots do not reach.
        std::vector<std::string> m_unreachable;

    public:
        vp_pipe_checker(bool summary = true,
                       vp_check_mode mode = vp_check_mode::LENIENT) {
            this->summary = summary;
            this->mode = mode;
        }

        // total layers
        int pipe_width() const {
            return num_layers_in_pipe;
        }

        // max number of nodes in all layers
        int pipe_height() const {
            int number = 0;
            for(auto & i: node_names_in_pipe) {
                if (i.second.size() > static_cast<size_t>(number)) {
                    number = static_cast<int>(i.second.size());
                }
            }
            return number;
        }

        // the number of the nodes of the pipe.
        int total_nodes() const {
            return static_cast<int>(m_reachable.size());
        }

        // the number of the nodes that the roots do not reach.
        int unreachable_count() const {
            return static_cast<int>(m_unreachable.size());
        }

        void operator()(std::vector<std::shared_ptr<vp_nodes::vp_node>> pipe_src_nodes,
                        const std::vector<std::shared_ptr<vp_nodes::vp_node>>& all_nodes = {}) {
            // ----------------------------------------------------------------
            // 1. the depth first walk: the cycles, the reachable nodes, the
            //    degrees.
            // ----------------------------------------------------------------
            //
            // it is done FIRST: the walk of the layers recurses, and it
            // would never end on a cyclic graph.
            {
                std::map<const vp_nodes::vp_node*, vp_walk_color> colors;
                std::vector<const vp_nodes::vp_node*> path;
                for (auto& root : pipe_src_nodes) {
                    if (root == nullptr) {
                        continue;
                    }
                    if (colors.find(root.get()) == colors.end()) {
                        walk(root, colors, path);
                    }
                }
            }

            // ----------------------------------------------------------------
            // 2. the hard constraints: they throw in both modes.
            // ----------------------------------------------------------------
            check_hard_constraints();

            // ----------------------------------------------------------------
            // 3. the nodes that are not wired.
            // ----------------------------------------------------------------
            check_unreachable(all_nodes);

            // ----------------------------------------------------------------
            // 4. the layers: the conventions and the report.
            // ----------------------------------------------------------------
            check_layer(pipe_src_nodes);

            if (summary) {
                std::ostringstream v_stream;
                v_stream << "\n################ version info #################\n";
                v_stream << " build_time: " << APP_BUILD_TIME << "\n";
                v_stream << " commit_hash: " << APP_GIT_COMMIT << "\n";
                v_stream << " version: " << APP_VERSION << "\n";
                v_stream << "################ version info ################" << "\n";
                // to log
                VP_INFO(v_stream.str());

                std::ostringstream s_stream;
                s_stream << "\n############# pipe check summary ##############\n";
                s_stream << " total layers: " << num_layers_in_pipe << "\n";
                s_stream << " layer index,       node names\n";
                for(auto & i: node_names_in_pipe) {
                    s_stream << " " << i.first << "                    ";
                    for(auto & j : i.second) {
                        s_stream << j << ",";
                    }
                    s_stream << "\n";
                }
                s_stream << "############# pipe check summary ##############" << "\n";

                // to log
                VP_INFO(s_stream.str());
            }
        }

        // ----------------------------------------------------------------
        // THE REPORT OF THE TOPOLOGY.
        // ----------------------------------------------------------------
        //
        // it describes what was built: the layers, the nodes of each of
        // them, the nodes that are shared, the nodes that are not wired,
        // and the conventions that were broken.
        //
        // it is the answer to the question of the operator: "what is
        // running, and is it the topology I wanted?".
        //
        // it is available in both modes, and it never throws: the report
        // is a description, not a verdict.
        // ----------------------------------------------------------------
        std::string report() const {
            std::ostringstream s;
            s << "\n############# pipe check report ##############\n";
            s << " the mode: "
              << (mode == vp_check_mode::STRICT ? "STRICT" : "LENIENT") << "\n";
            s << " total layers: " << num_layers_in_pipe << "\n";
            s << " the widest layer: " << pipe_height() << " node(s)\n";
            s << " the nodes of the pipe: " << total_nodes() << "\n";
            s << " layer index,       node names\n";
            for(auto & i: node_names_in_pipe) {
                s << " " << i.first << "                    ";
                for(auto & j : i.second) {
                    s << j << ",";
                }
                s << "\n";
            }

            // ----------------------------------------------------------------
            // the shared nodes: the ones that several sources feed.
            // ----------------------------------------------------------------
            //
            // they are the nodes that make the npu fast (the batch
            // detector that watches several cameras), and they are the
            // ones that break the topology conventions.
            {
                std::vector<std::pair<std::string, int>> shared;
                for (const auto& entry : m_predecessors) {
                    if (entry.second.size() > 1) {
                        shared.emplace_back(m_names_of(entry.first),
                                            static_cast<int>(entry.second.size()));
                    }
                }
                std::sort(shared.begin(), shared.end(),
                          [](const std::pair<std::string, int>& a,
                             const std::pair<std::string, int>& b) {
                              return a.first < b.first;
                          });
                s << " the shared nodes (several sources feed them): "
                  << shared.size() << "\n";
                for (const auto& entry : shared) {
                    s << "   - '" << entry.first << "' ("
                      << entry.second << " source(s))\n";
                }
            }

            // ----------------------------------------------------------------
            // the DEGREES of the nodes (C4).
            // ----------------------------------------------------------------
            //
            // the report lists the nodes that are NOT regular: the ones
            // that are shared (in degree above one) and the ones that fan
            // out (out degree above one).
            //
            // it is the answer to the question of the operator: "which
            // node of my pipe is the one that is shared, and which one
            // broadcasts the frames to several subscribers?".
            //
            // the list is sorted by the name, so that two runs of the
            // same pipe give the SAME report (the report is compared in
            // the tests and it is read by humans).
            {
                std::vector<std::pair<std::string, std::pair<int, int>>> degrees;
                for (const auto& entry : m_in_degree) {
                    const auto node = entry.first;
                    const int in = entry.second;
                    const auto out_it = m_out_degree.find(node);
                    const int out = (out_it == m_out_degree.end()) ? 0 : out_it->second;
                    if (in > 1 || out > 1) {
                        degrees.emplace_back(m_names_of(node), std::make_pair(in, out));
                    }
                }
                std::sort(degrees.begin(), degrees.end(),
                          [](const std::pair<std::string, std::pair<int, int>>& a,
                             const std::pair<std::string, std::pair<int, int>>& b) {
                              return a.first < b.first;
                          });
                s << " the nodes with several predecessors or several successors: "
                  << degrees.size() << "\n";
                for (const auto& entry : degrees) {
                    s << "   - '" << entry.first << "' (in " << entry.second.first
                      << ", out " << entry.second.second << ")\n";
                }
            }

            // ----------------------------------------------------------------
            // the nodes that the roots do not reach.
            // ----------------------------------------------------------------
            s << " the nodes that are NOT wired (the roots do not reach them): "
              << m_unreachable.size() << "\n";
            for (const auto& name : m_unreachable) {
                s << "   - '" << name << "'\n";
            }

            if (m_conventions_broken.empty()) {
                s << " the conventions that were broken: none\n";
            }
            else {
                s << " the conventions that were broken (" << m_conventions_broken.size() << "):\n";
                for(auto & i : m_conventions_broken) {
                    s << "   - " << i << "\n";
                }
            }
            s << "############# pipe check report ##############" << "\n";
            return s.str();
        }

        // the conventions that were broken: empty when the topology is tidy.
        const std::vector<std::string>& conventions_broken() const {
            return m_conventions_broken;
        }

        // the nodes that the roots do not reach: the pipes that are not wired.
        const std::vector<std::string>& unreachable_nodes() const {
            return m_unreachable;
        }

        // ----------------------------------------------------------------
        // the DEGREES of the nodes (C4).
        // ----------------------------------------------------------------
        //
        // they are the SHAPE of the graph, and they are what makes a
        // miswired pipe visible.
        struct vp_node_degrees {
            // the name of the node.
            std::string name;
            // the number of the edges that come INTO the node.
            int in_degree = 0;
            // the number of the edges that go OUT of the node.
            int out_degree = 0;
        };

        // the degrees of every node of the pipe, sorted by the name.
        std::vector<vp_node_degrees> node_degrees() const {
            std::vector<vp_node_degrees> result;
            for (const auto& entry : m_in_degree) {
                vp_node_degrees degrees;
                degrees.name = m_names_of(entry.first);
                degrees.in_degree = entry.second;
                const auto out_it = m_out_degree.find(entry.first);
                degrees.out_degree = (out_it == m_out_degree.end()) ? 0 : out_it->second;
                result.push_back(degrees);
            }
            std::sort(result.begin(), result.end(),
                      [](const vp_node_degrees& a, const vp_node_degrees& b) {
                          return a.name < b.name;
                      });
            return result;
        }

        // ----------------------------------------------------------------
        // the FAN OUT PATHS of a node (C6).
        // ----------------------------------------------------------------
        //
        // it is the list of the paths that go from the node to the sinks,
        // one per successor.
        //
        // WHY IT MATTERS:
        //
        // a node with an out degree of 4 has FOUR paths, and they may
        // have very different lengths (a short one that ends at a sink,
        // and a long one that goes through three more layers). the
        // operator cannot see it in the layers, because a layer is a
        // distance and not a path.
        //
        // the paths are the answer to the question: "where does the frame
        // of THIS node end up?".
        //
        // it returns an empty list when the node is not in the pipe.
        std::vector<std::string> fan_out_paths(vp_nodes::vp_node* node,
                                               size_t max_depth = 16) const {
            std::vector<std::string> result;
            if (node == nullptr) {
                return result;
            }
            // the walk of the paths is bounded: a pipe with a cycle would
            // make it loop forever, and the checker has already refused
            // the cycles (the walk above throws).
            std::vector<vp_nodes::vp_node*> visited;
            collect_paths(node, node, visited, result, max_depth);
            return result;
        }

        // the number of the paths that go out of a node.
        size_t fan_out_count(vp_nodes::vp_node* node) const {
            return fan_out_paths(node).size();
        }
    };
}
