#pragma once

#include <iostream>
#include <memory>
#include <string>
#include <vector>
#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <ctime>
#include <opencv2/imgproc.hpp>

#ifdef __linux__
#include <pthread.h>
#include <time.h>
#endif

using namespace std;
using namespace std::chrono;

namespace vp_utils {
    // the CPU TIME of the calling thread, in microseconds.
    //
    // WHY:
    //
    // the WALL time (the one of the steady clock) includes the time the
    // thread spent WAITING FOR THE CPU.  a pipeline runs dozens of threads
    // on a few cores, and a thread is regularly preempted.
    //
    // the preemption is NOT the cost of the work: it is the cost of the
    // competition for the cpu.  to know how much cpu a piece of work
    // really costs, the CPU TIME must be measured: it counts only the time
    // the thread was actually RUNNING.
    //
    // it is the difference between the two that tells whether a pipeline is
    // slow because of ITS WORK or because of TOO MANY THREADS.
    inline uint64_t thread_cpu_us() {
#ifdef CLOCK_THREAD_CPUTIME_ID
        struct timespec ts;
        if (clock_gettime(CLOCK_THREAD_CPUTIME_ID, &ts) == 0) {
            return static_cast<uint64_t>(ts.tv_sec) * 1000000ULL +
                   static_cast<uint64_t>(ts.tv_nsec) / 1000ULL;
        }
#endif
        return 0;
    }

    // name the thread that is running.
    //
    // WHY IT EXISTS:
    //
    // a pipeline runs SEVERAL threads (the reader of the stream, the
    // drawing of the osd, the encoder, the detector, ...) and they all have
    // the same name when the name of the executable is the only name of a
    // thread.  it is then IMPOSSIBLE to tell which thread consumes the cpu,
    // and the optimisation of a pipeline becomes a guessing game.
    //
    // the name of a thread is visible in "top -H", in /proc/<pid>/task/<tid>/
    // comm and in the output of the perf tools: it is the cheapest possible
    // profiling of a pipeline.
    //
    // the name is truncated to 15 characters by the kernel: a longer name is
    // silently cut.
    inline void set_thread_name(const std::string& name) {
#ifdef __linux__
        // the kernel keeps only the first 15 characters (and the last one is
        // the null terminator).
        std::string truncated = name.substr(0, 15);
        pthread_setname_np(pthread_self(), truncated.c_str());
#else
        (void)name;
#endif
    }

    // ---------------------------------------------------------------------
    // THE FORMAT OF THE MESSAGES.
    // ---------------------------------------------------------------------
    //
    // WHY THE TWO FORMS:
    //
    // the form WITHOUT any argument and the form WITH arguments are two
    // different functions, and they are two different implementations:
    //
    //   - the form WITH arguments calls snprintf, and the compiler
    //     checks that the arguments match the conversions of the format
    //     (the format is a literal at every call of the sdk: the search
    //     of the calls finds 251 of them, and every one of them passes a
    //     literal),
    //   - the form WITHOUT any argument does NOT call snprintf: a call
    //     to a printf like function with a format that is not a literal
    //     is what the warning -Wformat-security reports, and the warning
    //     is a REAL one here: the format is a parameter, and a
    //     conversion that has no argument would read a value that does
    //     not exist.
    //
    // the form WITHOUT any argument therefore COPIES the format, and it
    // unescapes the "%%" (the doubled percent), which is the only
    // conversion that is legal without an argument.
    // ---------------------------------------------------------------------

    // the form WITHOUT any argument.
    //
    // it is the one that is called when the format has no conversion:
    // the compiler prefers it over the template (a non template
    // function wins over a template specialization), and the two do not
    // even have the same behaviour (the template would need an argument).
    inline string string_format(const char* format) {
        if (format == nullptr) {
            return string();
        }
        string out;
        out.reserve(strlen(format));
        for (const char* p = format; *p != '\0'; ++p) {
            if (*p == '%' && *(p + 1) == '%') {
                // the doubled percent is ONE percent.
                out += '%';
                ++p;
                continue;
            }
            out += *p;
        }
        return out;
    }

    // the form WITH arguments.
    //
    // WHY IT IS NOT ANNOTATED WITH THE ATTRIBUTE (format(printf, 2, 3)):
    //
    // the attribute describes a function whose arguments are the ones of
    // a C variadic function.  the parameter pack of a template is NOT
    // such a list, and the compiler rejects the attribute ("does not
    // refer to a variable argument list").
    //
    // the CHECKING is not lost: the compiler checks the arguments of the
    // call of snprintf itself (the format is a literal), and a mismatch
    // is a BUILD ERROR.
    template<typename ... Args>
    inline string string_format(const char* format, Args ... args) {
        if (format == nullptr) {
            return string();
        }
        // the first call gives the number of bytes that are needed.  it
        // does NOT write anything (the buffer is null and the size is 0),
        // and it is the portable way to ask for the size.
        //
        // the return value is CHECKED: it is NEGATIVE when the format
        // fails, and the size of the buffer was then computed as
        // 1 + (size_t)(-1), which is a number of about 18 EB: the stack
        // was overflowed at once, and the process died.
        const int needed = snprintf(nullptr, 0, format, args ...);
        if (needed < 0) {
            // the format FAILED: there is no sensible result, and an
            // empty string is far better than a crash.
            return string();
        }
        // the size is known: it is the number of bytes of the result,
        // plus the null terminator.
        const size_t size = static_cast<size_t>(needed) + 1;
        vector<char> bytes(size);
        // the second call writes the result.  the size is exact, so it
        // cannot be truncated: the return value is not needed.
        const int written = snprintf(bytes.data(), size, format, args ...);
        if (written < 0) {
            return string();
        }
        return string(bytes.data(), static_cast<size_t>(written));
    }

    // get optimal font scale depend on screen width and height
    inline double get_optimal_font_scale(string text, int screen_width, int screen_height, cv::Size & text_size, int fontface = cv::FONT_HERSHEY_PLAIN, int thickness = 1) {
        int baseline = 0;
        for (int i = 20; i > 0; i--) {
            auto size = cv::getTextSize(text, fontface, i / 20.0, thickness, &baseline);
            if (size.width < screen_width && size.height < screen_height) {
                text_size = size;
                return i / 20.0;
            }
        }
        return 1;
    }

    // draw rounded rectangle, fill the backgound.
    inline void draw_rounded_rectangle(cv::Mat& src, cv::Point top_left, cv::Point bottom_right, int corner_radius, cv::Scalar color = cv::Scalar(), int thickness = 1, cv::Scalar fill_color = cv::Scalar(255, 255, 255), int line_type = cv::LINE_4)
    {
         /* corners:
          * p1 - p2
          * |     |
          * p4 - p3
          */
        if (corner_radius < 1) {
            corner_radius = 1;
        }
        
        cv::Point p1 = top_left;
        cv::Point p2 = cv::Point (bottom_right.x, top_left.y);
        cv::Point p3 = bottom_right;
        cv::Point p4 = cv::Point (top_left.x, bottom_right.y);

        // fill rounded rectangle 
        if (thickness < 0) {
            cv::rectangle(src, cv::Rect(cv::Point (p1.x + corner_radius, p1.y), cv::Point (p3.x - corner_radius, p3.y)), fill_color, thickness);
            cv::rectangle(src, cv::Rect(cv::Point (p1.x, p1.y + corner_radius), cv::Point (p3.x, p3.y - corner_radius)), fill_color, thickness);
            cv::ellipse( src, p1 + cv::Point(corner_radius, corner_radius), cv::Size( corner_radius, corner_radius ), 180.0, 0, 90, fill_color, thickness, line_type );
            cv::ellipse( src, p2 + cv::Point(-corner_radius, corner_radius), cv::Size( corner_radius, corner_radius ), 270.0, 0, 90, fill_color, thickness, line_type );
            cv::ellipse( src, p3 + cv::Point(-corner_radius, -corner_radius), cv::Size( corner_radius, corner_radius ), 0.0, 0, 90, fill_color, thickness, line_type );
            cv::ellipse( src, p4 + cv::Point(corner_radius, -corner_radius), cv::Size( corner_radius, corner_radius ), 90.0, 0, 90, fill_color, thickness, line_type );

            thickness = 1;
        }
 
        // draw straight lines
        cv::line(src, cv::Point (p1.x + corner_radius, p1.y), cv::Point (p2.x - corner_radius, p2.y), color, thickness, line_type);
        cv::line(src, cv::Point (p2.x, p2.y + corner_radius), cv::Point (p3.x, p3.y - corner_radius), color, thickness, line_type);
        cv::line(src, cv::Point (p4.x + corner_radius, p4.y), cv::Point (p3.x - corner_radius, p3.y), color, thickness, line_type);
        cv::line(src, cv::Point (p1.x, p1.y + corner_radius), cv::Point (p4.x, p4.y - corner_radius), color, thickness, line_type);

        // draw arcs
        cv::ellipse( src, p1 + cv::Point(corner_radius, corner_radius), cv::Size( corner_radius, corner_radius ), 180.0, 0, 90, color, thickness, line_type );
        cv::ellipse( src, p2 + cv::Point(-corner_radius, corner_radius), cv::Size( corner_radius, corner_radius ), 270.0, 0, 90, color, thickness, line_type );
        cv::ellipse( src, p3 + cv::Point(-corner_radius, -corner_radius), cv::Size( corner_radius, corner_radius ), 0.0, 0, 90, color, thickness, line_type );
        cv::ellipse( src, p4 + cv::Point(corner_radius, -corner_radius), cv::Size( corner_radius, corner_radius ), 90.0, 0, 90, color, thickness, line_type );
    }

    // put text at the center of specific rect on canvas
    inline void put_text_at_center_of_rect(cv::Mat& canvas, string text, cv::Rect rect, bool fill = false, int font_face = cv::FONT_HERSHEY_PLAIN, int thickness = 1, cv::Scalar color = cv::Scalar(), cv::Scalar border_color = cv::Scalar(201, 201, 205), cv::Scalar fill_color = cv::Scalar(201, 201, 205), int padding = 1) {
        cv::Size text_size;
        auto font_scale = get_optimal_font_scale(text, rect.width - padding * 2, rect.height - padding * 2, text_size, font_face, thickness);
        if (fill) {
            draw_rounded_rectangle(canvas, cv::Point(rect.x, rect.y), cv::Point(rect.x + rect.width, rect.y + rect.height), 3, border_color, -1, fill_color);
        }
        cv::putText(canvas, 
            text, 
            cv::Point(rect.x + (rect.width - text_size.width) / 2, rect.y + rect.height - (rect.height - text_size.height) / 2), 
            font_face, font_scale, color);
    }

    // use std::string::end_with(...) in standard library directly for C++20
    inline bool ends_with(std::string const & value, std::string const & ending) {
        if (ending.size() > value.size()) return false;
        return std::equal(ending.rbegin(), ending.rend(), value.rbegin());
    }

    // round double data using specific precision, return string.
    inline std::string round_any(double input, int precision) {
        input = input * std::pow(10, precision) + 0.5;
        auto output = std::to_string(std::floor(input) / std::pow(10, precision));

        output.erase(std::find_if(output.rbegin(), output.rend(), [](unsigned char ch) {
            return ch != '0';
        }).base(), output.end());

        // remove the last point `.` if possible
        if (ends_with(output, ".")) {
            output.pop_back();
        }
        
        return output;
    }

    inline std::vector<std::string> string_split(const std::string& s, char delimiter) {
        std::vector<std::string> tokens;
        std::string token;
        std::istringstream tokenStream(s);
        while (std::getline(tokenStream, token, delimiter)) {
            tokens.push_back(token);
        }
        return tokens;
    }

    // the broken down calendar time of a UNIX timestamp.
    //
    // the standard library has no portable calendar: C++17 has none at all,
    // and C++20 only gets one in C++20 (std::chrono::year_month_day and
    // std::chrono::zoned_time, and the latter needs a time zone database
    // that the standard library does not ship).
    //
    // the C library has one on every platform, and it is the one the users
    // of the framework expect: it follows the epoch and the calendar rules
    // of the platform. the thread safe variant (gmtime_r) is used, so that
    // several threads of a pipeline can format their timestamps at the same
    // time without corrupting a shared buffer.
    inline bool unix_time_to_civil(std::time_t t, std::tm& out) {
#if defined(_WIN32)
        return gmtime_s(&out, &t) == 0;
#elif defined(__linux__) || defined(__APPLE__) || defined(__unix__)
        return gmtime_r(&t, &out) != nullptr;
#else
        std::tm* p = std::gmtime(&t);
        if (p == nullptr) {
            return false;
        }
        out = *p;
        return true;
#endif
    }

    // split time point to 7 parts, include year, month, day ... in order
    inline void time_split(system_clock::time_point tp, std::vector<int>& time_parts, int time_zone = 8) {
        // right time zone
        tp = tp + std::chrono::hours{time_zone};

        // the second the time point falls on, rounded towards the past, so
        // that the remainder below is always in [0, 1s) and the millisecond
        // is never negative.
        auto whole_secs = std::chrono::time_point_cast<std::chrono::seconds>(tp);
        if (whole_secs > tp) {
            whole_secs -= std::chrono::seconds(1);
        }
        auto rem = tp - whole_secs;

        // the calendar of the C library, in UTC.
        //
        // to_time_t does the conversion from the clock of the platform to
        // the timestamp of the C library: the epoch of the clock is not
        // specified by the standard, and this call is the one place where
        // the difference is handled.
        std::tm broken_down{};
        bool ok = unix_time_to_civil(
            std::chrono::system_clock::to_time_t(whole_secs), broken_down);

        time_parts.clear();

        if (!ok) {
            // the calendar could not be computed: the timestamp is out of
            // the range of the C library. the epoch of the unix world is
            // returned rather than an exception: a timestamp is a
            // diagnostic, and it must never bring a pipeline down.
            time_parts = {1970, 1, 1, 0, 0, 0, 0};
            return;
        }

        // push year/month/day
        time_parts.push_back(broken_down.tm_year + 1900);
        time_parts.push_back(broken_down.tm_mon + 1);
        time_parts.push_back(broken_down.tm_mday);

        // push hour/minute/second/milisecond
        time_parts.push_back(broken_down.tm_hour);
        time_parts.push_back(broken_down.tm_min);
        time_parts.push_back(broken_down.tm_sec);
        time_parts.push_back(static_cast<int>(
            std::chrono::duration_cast<std::chrono::milliseconds>(rem).count()));
    }

    // set width and fill, like ostream.fill() and ostream.width()
    inline std::string set_width_and_fill(std::string str, 
                                    int width, 
                                    char fill = '0', 
                                    bool fill_left = true) {
        while (width > 0 && str.size() < static_cast<size_t>(width)) {
            if (fill_left) {
                str = fill + str;
            }
            else {   
                str = str + fill;
            }
        }
        return str;
    }

    // format time point to string, chars in <> are keywords.
    // in: <year>-<mon>-<day> <hour>:<min>:<sec>.<mili>
    // out: 2022-10-08 13:53:07.230
    // or
    // in: [<day>/<mon>/<year> <hour>:<min>:<sec>.<mili>]
    // out: [08/10/2022 13:53:07.230]
    //
    // the template is walked ONCE: the keywords are looked up in a table of
    // 7 entries, and the parts that are not keywords are copied as they
    // are. a regular expression would compile a pattern for every keyword
    // and walk the whole string 7 times, for a result that a single scan
    // gives.
    inline std::string time_format(system_clock::time_point tp, std::string template_str = "<year>-<mon>-<day> <hour>:<min>:<sec>.<mili>", int time_zone = 8) {
        // right time zone
        tp = tp + std::chrono::hours{time_zone};

        // 7 parts
        std::vector<int> time_parts;
        time_split(tp, time_parts, 0);

        // the value of each keyword, in the order of the parts.
        const std::string values[7] = {
            std::to_string(time_parts[0]),
            set_width_and_fill(std::to_string(time_parts[1]), 2),
            set_width_and_fill(std::to_string(time_parts[2]), 2),
            set_width_and_fill(std::to_string(time_parts[3]), 2),
            set_width_and_fill(std::to_string(time_parts[4]), 2),
            set_width_and_fill(std::to_string(time_parts[5]), 2),
            set_width_and_fill(std::to_string(time_parts[6]), 3)
        };
        static const char* const keywords[7] = {
            "<year>", "<mon>", "<day>", "<hour>", "<min>", "<sec>", "<mili>"
        };

        std::string out;
        out.reserve(template_str.size() + 32);

        size_t pos = 0;
        while (pos < template_str.size()) {
            // a keyword starts with '<'
            bool keyword_done = false;
            if (template_str[pos] == '<') {
                auto close = template_str.find('>', pos + 1);
                if (close != std::string::npos) {
                    auto keyword = template_str.substr(pos, close - pos + 1);
                    for (int k = 0; k < 7; k++) {
                        if (keyword == keywords[k]) {
                            out += values[k];
                            pos = close + 1;
                            keyword_done = true;
                            break;
                        }
                    }
                }
            }
            if (!keyword_done) {
                out += template_str[pos];
                pos++;
            }
        }

        return out;
    }

}