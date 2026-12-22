
#include "vp/utils/logger/vp_logger.h"

#include <unistd.h>

namespace vp_utils {
        
    vp_logger::vp_logger(/* args */)
    {
    }
    
    vp_logger::~vp_logger() {
        die();
        if (log_writer_th.joinable()) {
            log_writer_th.join();
        }
    }

    void vp_logger::die() {
        alive = false;
        std::lock_guard<std::mutex> guard(log_cache_mutex);
        log_cache.push("die");
        log_cache_semaphore.signal();
    }

    void vp_logger::init() {
        // ------------------------------------------------------------------
        // IT IS IDEMPOTENT (the fix of the sdk).
        // ------------------------------------------------------------------
        //
        // the logger is a SINGLETON: the thread that writes the log is
        // started ONCE, by the first call to init().
        //
        // a second call that started a second thread would overwrite the
        // std::thread object of the first one, and the destructor of that
        // object would then call std::terminate():
        //
        //   terminate called without an active exception
        //   #7  vp_utils::vp_logger::init()
        //   #8  vpsdk::Pipeline::Pipeline(vpsdk::PipelineConfig const&)
        //
        // it was measured on the board: an application that builds SEVERAL
        // pipelines (the orchestration of several pipelines) died on the
        // construction of the second one.
        //
        // the configuration is applied by the caller BEFORE the call (the
        // VP_SET_LOG_* macros), so the only thing that init() has to do when
        // the logger is already running is NOTHING.
        if (inited) {
            return;
        }

        inited = true;

        // ------------------------------------------------------------------
        // the CONSOLE of the framework.
        // ------------------------------------------------------------------
        //
        // it is a COPY of the standard output of the process, taken NOW.
        //
        // WHY:
        //
        // the sdk redirects the standard output to the file of the log
        // (the traces of the media sdk are written there, and the vendor
        // does not let us silence them).  the lines of the framework must
        // still reach the console of the operator, and they therefore go
        // to this copy.
        //
        // the copy is taken BEFORE the redirection of the media sdk: the
        // redirection happens later (in vp_mpp_runtime), when the pipeline
        // is built.
        if (console_fd < 0) {
            console_fd = ::dup(STDOUT_FILENO);
        }

        // initialize file writer
        file_writer.init(log_dir, log_file_name_template);

        // ------------------------------------------------------------------
        // the SINGLE FILE of the log.
        // ------------------------------------------------------------------
        //
        // it is opened in APPEND mode: a restart of the application does
        // not destroy the log of the previous run, and the supervisor of
        // the deployment reads a continuous history.
        //
        // the failure is NOT fatal: a log that cannot be written must not
        // stop a pipeline.  the sdk says so and goes on.
        if (!log_file.empty()) {
            std::lock_guard<std::mutex> guard(log_file_mutex);
            log_file_stream.open(log_file, std::ios::out | std::ios::app);
            if (!log_file_stream.is_open()) {
                log_file_stream.clear();
                std::fprintf(stderr,
                             "[logger] the log file '%s' cannot be opened: "
                             "the log goes to the console only\n",
                             log_file.c_str());
            }
        }

        // run thread
        auto t = std::thread(&vp_logger::log_write_run, this);
        log_writer_th = std::move(t);
    }

    void vp_logger::log(vp_log_level level, const std::string& message, const char* code_file, int code_line) {
        // make sure logger is initialized
        //
        // WHY IT DOES NOT THROW ANY MORE (the P15 fix):
        //
        // the old code threw a "const char*" when the logger was not
        // initialized.  a throw in a THREAD that does not catch it calls
        // std::terminate(), and the WHOLE PROCESS dies:
        //
        //   terminate called after throwing an instance of 'char const*'
        //   __cxa_throw
        //   vp_utils::vp_logger::log()
        //   vp_rtsp_server::client_loop()
        //
        // a LOG CALL MUST NEVER KILL THE PRODUCT: the message is simply
        // dropped when the logger is not ready.  the logger is normally
        // initialized by the application at its startup, and the threads
        // of the nodes are started after.
        if (!inited) {
            // the console is used directly: it is always available, and it
            // keeps the diagnostic when the logger is not initialized.
            if (log_to_console) {
                fprintf(stderr, "[%s:%d] %s\n", code_file, code_line, message.c_str());
            }
            return;
        }
        
        // level filter
        if (level > log_level.load()) {
            return;
        }
        
        // keywords filter for debug level
        if (level == vp_log_level::DEBUG && keywords_for_debug_log.size() != 0) {
            bool filterd = true;
            for(auto& keywords: keywords_for_debug_log) {
                if (message.find(keywords) != std::string::npos) {
                    filterd = false;
                    break;
                }
            }
            if (filterd) {
                return;
            }
        }
        
        /* create log */
        std::string new_log = "";
        // 100% true for log time
        if (include_time) {
            new_log += vp_utils::time_format(NOW, log_time_templete);
        }

        // log level
        if (include_level) {
            new_log += "[" + log_level_names.at(level) + "]";
        }

        // thread id
        if (include_thread_id) {
            auto id = std::this_thread::get_id();
            std::stringstream ss;
            ss << std::hex << id;  // to hex
            auto thread_id = ss.str(); 
            new_log += "[" + thread_id + "]";
        }
        
        // code location
        if (include_code_location) {
            new_log += "[" + std::string(code_file) + ":" + std::to_string(code_line) + "]";
        }

        new_log += " " + message;

        /* write to cache */
        // min lock range
        std::lock_guard<std::mutex> guard(log_cache_mutex);
        log_cache.push(new_log);
        // notify
        log_cache_semaphore.signal();
    }

    void vp_logger::log_write_run() {
        bool log_thres_warned = false;
        /* below code runs in single thread */
        while (inited && alive) {
            // wait for data
            log_cache_semaphore.wait();
            // the dequeue is under the SAME mutex as the enqueue: the
            // producer pushes while this thread pops, and the deque is not
            // safe for that without the lock.
            std::string log;
            {
                std::lock_guard<std::mutex> guard(log_cache_mutex);
                if (log_cache.empty()) {
                    continue;
                }
                log = log_cache.front();
                log_cache.pop();
            }

            if (log == "die") {
                continue;
            }
            
            /* watch the log cache size */
            auto log_cache_size = 0;
            {
                // min lock range
                std::lock_guard<std::mutex> guard(log_cache_mutex);
                log_cache_size = log_cache.size();
            }
            if (!log_thres_warned && log_cache_size > log_cache_warn_threshold.load()) {
                VP_WARN(vp_utils::string_format("[logger] log cache size is exceeding threshold! cache size is: [%d], threshold is: [%d]", log_cache_size, log_cache_warn_threshold.load()));
                log_thres_warned = true;  // warn 1 time
            }
            if (log_cache_size <= log_cache_warn_threshold) {
                log_thres_warned = false;
            }
            
            /* write to devices */
            if (log_to_console) {
                write_to_console(log);
            }
            
            if (log_to_file) {
                write_to_file(log);
            }

        }
    }

    void vp_logger::write_to_console(const std::string& log) {
        // the CONSOLE of the framework is the ORIGINAL standard output of
        // the process.
        //
        // WHY:
        //
        // the sdk redirects the standard output to the file of the log,
        // so that the traces of the media sdk (which the vendor does not
        // let us silence) do not drown the console of the deployment.
        // the lines of the framework must still reach the console of the
        // operator, and they therefore go to the descriptor that was the
        // standard output BEFORE the redirection.
        if (console_fd >= 0) {
            const std::string line = log + "\n";
            // the write is done with write(), and not with std::cout: the
            // stream of the standard output may have been redirected in the
            // meantime, and the lines of the framework must land in the
            // right place.
            ssize_t written = 0;
            const ssize_t total = static_cast<ssize_t>(line.size());
            while (written < total) {
                const ssize_t n = ::write(console_fd, line.data() + written,
                                          static_cast<size_t>(total - written));
                if (n <= 0) {
                    break;
                }
                written += n;
            }
            return;
        }
        std::cout << log << std::endl;
    }

    void vp_logger::write_to_file(const std::string& log) {
        // file_writer.write(log);
        file_writer << log;

        // the SINGLE FILE, when it is asked for.
        //
        // the lock is needed: the stream is written by the thread of the
        // logger only, but it is closed by the destructor of the logger,
        // and a pipeline that is destroyed while the thread writes would
        // otherwise write on a closed stream.
        if (!log_file.empty()) {
            std::lock_guard<std::mutex> guard(log_file_mutex);
            if (log_file_stream.is_open()) {
                log_file_stream << log << std::endl;
                log_file_stream.flush();
            }
        }
    }

}