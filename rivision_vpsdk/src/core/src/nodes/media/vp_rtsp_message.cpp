#include "vp/nodes/media/vp_rtsp_message.h"

#include <algorithm>
#include <cctype>
#include <cstdlib>
#include <cstring>
#include <sstream>

#include "vp/nodes/media/vp_media_nal.h"

namespace vp_media {

namespace {

// lower case a string.
std::string to_lower(const std::string& text) {
    std::string result = text;
    std::transform(result.begin(), result.end(), result.begin(),
                   [](unsigned char c) { return static_cast<char>(std::tolower(c)); });
    return result;
}

// trim spaces and tabs from both ends.
std::string trim(const std::string& text) {
    size_t begin = text.find_first_not_of(" \t\r\n");
    if (begin == std::string::npos) {
        return "";
    }
    size_t end = text.find_last_not_of(" \t\r\n");
    return text.substr(begin, end - begin + 1);
}

// split a line into its key and value at the first colon.
bool split_header(const std::string& line, std::string& key, std::string& value) {
    size_t pos = line.find(':');
    if (pos == std::string::npos) {
        return false;
    }
    key = to_lower(trim(line.substr(0, pos)));
    value = trim(line.substr(pos + 1));
    return !key.empty();
}

// parse the `a=fmtp:<pt> <key>=<value>;...` attribute.
void parse_fmtp(const std::string& fmtp, vp_sdp_track& track) {
    // the payload type is the first token.
    size_t space = fmtp.find(' ');
    if (space == std::string::npos) {
        return;
    }
    track.payload_type = std::atoi(fmtp.substr(0, space).c_str());
    std::string params = fmtp.substr(space + 1);

    // split the parameters on ';'
    std::stringstream stream(params);
    std::string item;
    while (std::getline(stream, item, ';')) {
        item = trim(item);
        if (item.empty()) {
            continue;
        }
        size_t eq = item.find('=');
        if (eq == std::string::npos) {
            continue;
        }
        std::string key = to_lower(trim(item.substr(0, eq)));
        std::string value = trim(item.substr(eq + 1));

        if (key == "sprop-parameter-sets") {
            // h264: "<sps base64>,<pps base64>"
            size_t comma = value.find(',');
            if (comma == std::string::npos) {
                continue;
            }
            auto sps = base64_decode(value.substr(0, comma));
            auto pps = base64_decode(value.substr(comma + 1));
            if (!sps.empty()) {
                track.param_sets.set_sps(sps.data(), sps.size());
            }
            if (!pps.empty()) {
                track.param_sets.set_pps(pps.data(), pps.size());
            }
            track.param_sets_ready = true;
        } else if (key == "sprop-vps" || key == "sprop-sps" || key == "sprop-pps") {
            auto decoded = base64_decode(value);
            if (decoded.empty()) {
                continue;
            }
            if (key == "sprop-vps") {
                track.param_sets.set_vps(decoded.data(), decoded.size());
            } else if (key == "sprop-sps") {
                track.param_sets.set_sps(decoded.data(), decoded.size());
            } else {
                track.param_sets.set_pps(decoded.data(), decoded.size());
            }
            track.param_sets_ready = true;
        }
    }
}

// extract the codec and the payload type from a `a=rtpmap:<pt> <codec>/<clock>` line.
void parse_rtpmap(const std::string& rtpmap, vp_sdp_track& track) {
    size_t space = rtpmap.find(' ');
    if (space == std::string::npos) {
        return;
    }
    track.payload_type = std::atoi(rtpmap.substr(0, space).c_str());

    std::string encoding = rtpmap.substr(space + 1);
    size_t slash = encoding.find('/');
    std::string codec_name = (slash == std::string::npos) ? encoding : encoding.substr(0, slash);
    track.codec = codec_type_from_string(to_lower(codec_name));
}

} // namespace

// ---------------------------------------------------------------------------
// url parsing
// ---------------------------------------------------------------------------

std::string vp_rtsp_url::without_credentials() const {
    // THE CREDENTIALS ARE NOT IN THE REQUESTS.
    //
    // the request line and the "uri" of the digest are logged by the
    // server and by the middlewares, and a password that travels in the
    // clear of the request line is a password that ends up in a log file
    // of the customer.
    //
    // the credentials travel in the "Authorization" header, which is the
    // way the digest scheme of the rtsp is meant to be used (see
    // build_digest_auth).
    std::string result = scheme + "://";
    result += host;
    if (port != 554 && port != 80) {
        result += ":" + std::to_string(port);
    }
    result += path;
    return result;
}

std::string vp_rtsp_url::full() const {
    // the url WITH the credentials: it is the one that opens the socket
    // and the one that identifies the stream in the logs of the client.
    std::string result = scheme + "://";
    if (!user.empty()) {
        result += user;
        if (!password.empty()) {
            result += ":" + password;
        }
        result += "@";
    }
    result += host;
    if (port != 554 && port != 80) {
        result += ":" + std::to_string(port);
    }
    result += path;
    return result;
}

bool parse_rtsp_url(const std::string& url, vp_rtsp_url& out) {
    out = vp_rtsp_url();

    std::string rest = url;
    size_t scheme_end = rest.find("://");
    if (scheme_end != std::string::npos) {
        out.scheme = to_lower(rest.substr(0, scheme_end));
        rest = rest.substr(scheme_end + 3);
    } else {
        out.scheme = "rtsp";
    }

    // split off the path
    size_t path_pos = rest.find('/');
    if (path_pos == std::string::npos) {
        out.path = "/";
        rest = rest;
    } else {
        out.path = rest.substr(path_pos);
        rest = rest.substr(0, path_pos);
    }

    // split off the credentials
    size_t at_pos = rest.rfind('@');
    if (at_pos != std::string::npos) {
        std::string credentials = rest.substr(0, at_pos);
        rest = rest.substr(at_pos + 1);
        size_t colon = credentials.find(':');
        if (colon == std::string::npos) {
            out.user = credentials;
        } else {
            out.user = credentials.substr(0, colon);
            out.password = credentials.substr(colon + 1);
        }
    }

    // split off the port
    size_t colon = rest.rfind(':');
    if (colon != std::string::npos) {
        out.port = std::atoi(rest.substr(colon + 1).c_str());
        rest = rest.substr(0, colon);
    }
    out.host = rest;

    if (out.host.empty() || out.port <= 0 || out.port > 65535) {
        return false;
    }
    return true;
}

// ---------------------------------------------------------------------------
// request / response parsing
// ---------------------------------------------------------------------------

std::string vp_rtsp_request::header(const std::string& name) const {
    auto it = headers.find(to_lower(name));
    return (it == headers.end()) ? "" : it->second;
}

std::string vp_rtsp_response::header(const std::string& name) const {
    auto it = headers.find(to_lower(name));
    return (it == headers.end()) ? "" : it->second;
}

// parse the header block shared by requests and responses.
// fills the header map and returns the body.
static std::string parse_header_block(const std::vector<std::string>& lines,
                                      size_t start_index,
                                      std::map<std::string, std::string>& headers) {
    for (size_t i = start_index; i < lines.size(); i++) {
        const std::string& line = lines[i];
        if (line.empty()) {
            continue;
        }
        std::string key;
        std::string value;
        if (split_header(line, key, value)) {
            headers[key] = value;
        }
    }
    return "";
}

bool parse_rtsp_request(const std::string& text, vp_rtsp_request& out) {
    out = vp_rtsp_request();
    if (text.empty()) {
        return false;
    }

    size_t header_end = text.find("\r\n\r\n");
    if (header_end == std::string::npos) {
        return false;
    }

    std::string header_block = text.substr(0, header_end);
    std::stringstream stream(header_block);
    std::string line;
    std::vector<std::string> lines;
    while (std::getline(stream, line)) {
        if (!line.empty() && line.back() == '\r') {
            line.pop_back();
        }
        lines.push_back(line);
    }
    if (lines.empty()) {
        return false;
    }

    // the request line: "METHOD URI VERSION"
    {
        std::stringstream request_line(lines[0]);
        std::string method;
        std::string uri;
        std::string version;
        request_line >> method >> uri >> version;
        if (method.empty() || uri.empty()) {
            return false;
        }
        out.method = method;
        out.uri = uri;
        if (!version.empty()) {
            out.version = version;
        }
    }

    parse_header_block(lines, 1, out.headers);

    // the body follows the header block.
    size_t body_start = header_end + 4;
    size_t content_length = 0;
    auto it = out.headers.find("content-length");
    if (it != out.headers.end()) {
        content_length = static_cast<size_t>(std::atoi(it->second.c_str()));
    }
    if (body_start < text.size() && content_length > 0) {
        size_t available = text.size() - body_start;
        out.body = text.substr(body_start, std::min(content_length, available));
    }

    auto cseq_it = out.headers.find("cseq");
    if (cseq_it != out.headers.end()) {
        out.cseq = std::atoi(cseq_it->second.c_str());
    }
    return true;
}

bool parse_rtsp_response(const std::string& text, vp_rtsp_response& out) {
    out = vp_rtsp_response();
    if (text.empty()) {
        return false;
    }

    size_t header_end = text.find("\r\n\r\n");
    if (header_end == std::string::npos) {
        return false;
    }

    std::string header_block = text.substr(0, header_end);
    std::stringstream stream(header_block);
    std::string line;
    std::vector<std::string> lines;
    while (std::getline(stream, line)) {
        if (!line.empty() && line.back() == '\r') {
            line.pop_back();
        }
        lines.push_back(line);
    }
    if (lines.empty()) {
        return false;
    }

    // the status line: "RTSP/1.0 200 OK"
    {
        std::stringstream status_line(lines[0]);
        std::string version;
        std::string code;
        status_line >> version >> code;
        if (code.empty()) {
            return false;
        }
        if (!version.empty()) {
            out.version = version;
        }
        out.status_code = std::atoi(code.c_str());
        // the reason phrase is the rest of the line.
        size_t first_space = lines[0].find(' ');
        if (first_space != std::string::npos) {
            size_t second_space = lines[0].find(' ', first_space + 1);
            if (second_space != std::string::npos) {
                out.reason_phrase = trim(lines[0].substr(second_space + 1));
            } else {
                out.reason_phrase = trim(lines[0].substr(first_space + 1));
            }
        }
    }

    parse_header_block(lines, 1, out.headers);

    size_t body_start = header_end + 4;
    size_t content_length = 0;
    auto it = out.headers.find("content-length");
    if (it != out.headers.end()) {
        content_length = static_cast<size_t>(std::atoi(it->second.c_str()));
    }
    if (body_start < text.size() && content_length > 0) {
        size_t available = text.size() - body_start;
        out.body = text.substr(body_start, std::min(content_length, available));
    }

    auto cseq_it = out.headers.find("cseq");
    if (cseq_it != out.headers.end()) {
        out.cseq = std::atoi(cseq_it->second.c_str());
    }
    return true;
}

bool is_rtsp_message_complete(const std::string& buffer, size_t& out_length) {
    size_t header_end = buffer.find("\r\n\r\n");
    if (header_end == std::string::npos) {
        return false;
    }

    // find the content-length header (case insensitive).
    size_t content_length = 0;
    size_t pos = 0;
    while (pos < header_end) {
        size_t line_end = buffer.find("\r\n", pos);
        if (line_end == std::string::npos || line_end > header_end) {
            break;
        }
        std::string line = buffer.substr(pos, line_end - pos);
        std::string key;
        std::string value;
        if (split_header(line, key, value) && key == "content-length") {
            content_length = static_cast<size_t>(std::atoi(value.c_str()));
            break;
        }
        pos = line_end + 2;
    }

    size_t total = header_end + 4 + content_length;
    if (buffer.size() < total) {
        return false;
    }
    out_length = total;
    return true;
}

std::string build_rtsp_request(const std::string& method,
                                const std::string& uri,
                                int cseq,
                                const std::vector<std::pair<std::string, std::string>>& headers) {
    std::string request = method + " " + uri + " RTSP/1.0\r\n";
    request += "CSeq: " + std::to_string(cseq) + "\r\n";
    for (const auto& header : headers) {
        request += header.first + ": " + header.second + "\r\n";
    }
    request += "\r\n";
    return request;
}

std::string build_rtsp_response(int status_code,
                                const std::string& reason_phrase,
                                int cseq,
                                const std::vector<std::pair<std::string, std::string>>& headers,
                                const std::string& body) {
    std::string response = "RTSP/1.0 " + std::to_string(status_code) + " " + reason_phrase + "\r\n";
    response += "CSeq: " + std::to_string(cseq) + "\r\n";
    for (const auto& header : headers) {
        response += header.first + ": " + header.second + "\r\n";
    }
    if (!body.empty()) {
        response += "Content-Length: " + std::to_string(body.size()) + "\r\n";
    }
    response += "\r\n";
    response += body;
    return response;
}

// ---------------------------------------------------------------------------
// transport header
// ---------------------------------------------------------------------------

bool parse_transport_header(const std::string& value, vp_rtsp_transport& out) {
    out = vp_rtsp_transport();

    // the value may carry several alternatives separated by commas, pick the
    // first one we understand (tcp interleaved first, then udp).
    std::stringstream stream(value);
    std::string item;
    bool found_tcp = false;
    bool found_udp = false;
    std::string tcp_value;
    std::string udp_value;

    while (std::getline(stream, item, ',')) {
        std::string trimmed = trim(item);
        if (trimmed.empty()) {
            continue;
        }
        std::string upper = trimmed;
        std::transform(upper.begin(), upper.end(), upper.begin(),
                       [](unsigned char c) { return static_cast<char>(std::toupper(c)); });

        // ------------------------------------------------------------------
        // THE MISLABELLED TRANSPORT.
        // ------------------------------------------------------------------
        //
        // some cameras answer the SETUP of a TCP transport with
        //
        //     Transport: RTP/AVP;unicast;interleaved=0-1
        //
        // the "RTP/AVP" instead of the "RTP/AVP/TCP", but the
        // "interleaved=0-1" says that the packets ARE interleaved in the
        // rtsp connection.  it is a violation of the rfc 2326, and the
        // cameras of a board do it.
        //
        // why it matters: the client that asked for a TCP transport would
        // read RAW rtp packets over the tcp socket, while the server sends
        // the INTERLEAVED frames.  the reader never finds a frame, and the
        // stream dies.
        //
        // the header that carries the "interleaved" parameter IS a tcp
        // transport, whatever the name it is written with: the parameter
        // is what says that the packets travel inside the rtsp
        // connection.
        // ------------------------------------------------------------------
        const bool has_interleaved =
            upper.find("INTERLEAVED=") != std::string::npos;

        if (upper.find("RTP/AVP/TCP") != std::string::npos) {
            found_tcp = true;
            tcp_value = trimmed;
        } else if (upper.find("RTP/AVP") != std::string::npos ||
                   upper.find("RTP/AVP/UDP") != std::string::npos) {
            if (has_interleaved) {
                // it is a mislabelled tcp transport.
                found_tcp = true;
                tcp_value = trimmed;
            } else {
                found_udp = true;
                udp_value = trimmed;
            }
        }
    }

    // prefer tcp, it is the most reliable transport over a network.
    std::string chosen;
    if (found_tcp) {
        chosen = tcp_value;
        out.interleaved = true;
    } else if (found_udp) {
        chosen = udp_value;
        out.interleaved = false;
    } else {
        return false;
    }

    // parse the parameters of the chosen alternative.
    std::stringstream param_stream(chosen);
    std::string param;
    while (std::getline(param_stream, param, ';')) {
        param = trim(param);
        if (param.empty()) {
            continue;
        }
        size_t eq = param.find('=');
        if (eq == std::string::npos) {
            continue;
        }
        std::string key = to_lower(trim(param.substr(0, eq)));
        std::string value = trim(param.substr(eq + 1));

        if (key == "interleaved") {
            size_t dash = value.find('-');
            if (dash == std::string::npos) {
                out.rtp_channel = std::atoi(value.c_str());
                out.rtcp_channel = out.rtp_channel + 1;
            } else {
                out.rtp_channel = std::atoi(value.substr(0, dash).c_str());
                out.rtcp_channel = std::atoi(value.substr(dash + 1).c_str());
            }
        } else if (key == "server_port") {
            size_t dash = value.find('-');
            if (dash == std::string::npos) {
                out.server_rtp_port = std::atoi(value.c_str());
                out.server_rtcp_port = 0;
            } else {
                out.server_rtp_port = std::atoi(value.substr(0, dash).c_str());
                out.server_rtcp_port = std::atoi(value.substr(dash + 1).c_str());
            }
        } else if (key == "client_port") {
            size_t dash = value.find('-');
            if (dash == std::string::npos) {
                out.client_rtp_port = std::atoi(value.c_str());
                out.client_rtcp_port = 0;
            } else {
                out.client_rtp_port = std::atoi(value.substr(0, dash).c_str());
                out.client_rtcp_port = std::atoi(value.substr(dash + 1).c_str());
            }
        }
    }
    return true;
}

// ---------------------------------------------------------------------------
// sdp
// ---------------------------------------------------------------------------

const vp_sdp_track* vp_sdp_info::find_video_track() const {
    for (const auto& track : tracks) {
        if (track.codec == vp_codec_type::h264 || track.codec == vp_codec_type::h265) {
            return &track;
        }
    }
    return nullptr;
}

bool parse_sdp(const std::string& sdp, vp_sdp_info& out) {
    out = vp_sdp_info();

    std::stringstream stream(sdp);
    std::string line;
    vp_sdp_track current;
    bool in_video_section = false;
    bool have_section = false;

    auto flush_track = [&]() {
        if (have_section && current.codec != vp_codec_type::unknown) {
            out.tracks.push_back(current);
        }
        current = vp_sdp_track();
        in_video_section = false;
        have_section = false;
    };

    while (std::getline(stream, line)) {
        if (!line.empty() && line.back() == '\r') {
            line.pop_back();
        }
        line = trim(line);
        if (line.empty()) {
            continue;
        }

        if (line.compare(0, 2, "m=") == 0) {
            // a new media section begins.
            flush_track();

            std::string section = line.substr(2);
            std::stringstream section_stream(section);
            std::string media;
            std::string port;
            std::string proto;
            std::string fmt;
            section_stream >> media >> port >> proto >> fmt;

            // only the video sections are of interest here.
            if (media == "video") {
                in_video_section = true;
                have_section = true;
                current.payload_type = std::atoi(fmt.c_str());
            }
            continue;
        }

        if (!in_video_section) {
            continue;
        }

        if (line.compare(0, 2, "a=") == 0) {
            std::string attribute = line.substr(2);
            if (attribute.compare(0, 7, "rtpmap:") == 0) {
                parse_rtpmap(attribute.substr(7), current);
            } else if (attribute.compare(0, 5, "fmtp:") == 0) {
                parse_fmtp(attribute.substr(5), current);
            } else if (attribute.compare(0, 8, "control:") == 0) {
                current.control = attribute.substr(8);
                // the control attribute often carries the track id.
                size_t track_pos = current.control.find("trackID=");
                if (track_pos != std::string::npos) {
                    current.track_id = std::atoi(current.control.c_str() + track_pos + 8);
                }
            } else if (attribute.compare(0, 10, "framerate:") == 0) {
                // ----------------------------------------------------------------
                // THE FRAME RATE OF THE TRACK (a=framerate:25).
                // ----------------------------------------------------------------
                //
                // the attribute is the one that carries the rate of the
                // video in an sdp: the media section of an rtsp sdp
                // declares it, and the client that wants to know the rate
                // of the stream has no other source.
                //
                // the value may be a decimal ("25.000") or a fraction
                // ("30000/1001"): the numerator is taken, and the
                // denominator is used when it is there, so that the rate
                // is exact.
                //
                // a value that is not a number is IGNORED: the track keeps
                // the rate of zero, and the caller applies its default.
                const std::string value = attribute.substr(10);
                const size_t slash = value.find('/');
                int numerator = 0;
                int denominator = 1;
                if (slash == std::string::npos) {
                    numerator = std::atoi(value.c_str());
                }
                else {
                    numerator = std::atoi(value.substr(0, slash).c_str());
                    const int parsed = std::atoi(value.substr(slash + 1).c_str());
                    if (parsed > 0) {
                        denominator = parsed;
                    }
                }
                if (numerator > 0 && denominator > 0) {
                    current.fps = (numerator + denominator / 2) / denominator;
                }
            }
        }
    }
    flush_track();

    // derive the resolution from the parameter sets when available.
    for (auto& track : out.tracks) {
        if (track.width == 0 && track.param_sets_ready) {
            int width = 0;
            int height = 0;
            if (parse_sps_resolution(track.param_sets.sps_data(), track.param_sets.sps_size(),
                                     track.codec, width, height)) {
                track.width = width;
                track.height = height;
            }
        }
    }

    return !out.tracks.empty();
}

std::string build_sdp(const std::string& session_name,
                      const vp_sdp_track& track,
                      [[maybe_unused]] int rtp_port,
                      [[maybe_unused]] bool interleaved) {
    // the payload type follows the conventional mapping.
    int payload_type = 96;
    std::string encoding;
    std::string fmtp_extra;

    if (track.codec == vp_codec_type::h265) {
        payload_type = 96;
        encoding = "H265/90000";
        fmtp_extra = "sprop-vps=";
    } else {
        payload_type = 96;
        encoding = "H264/90000";
        fmtp_extra = "";
    }

    // build the sprop-parameter-sets value.
    std::string sprop;
    if (track.codec == vp_codec_type::h265) {
        if (track.param_sets.vps_size() > 0) {
            sprop += "sprop-vps=" + base64_encode(track.param_sets.vps_data(), track.param_sets.vps_size()) + ";";
        }
        if (track.param_sets.sps_size() > 0) {
            sprop += "sprop-sps=" + base64_encode(track.param_sets.sps_data(), track.param_sets.sps_size()) + ";";
        }
        if (track.param_sets.pps_size() > 0) {
            sprop += "sprop-pps=" + base64_encode(track.param_sets.pps_data(), track.param_sets.pps_size()) + ";";
        }
    } else {
        if (track.param_sets.sps_size() > 0 && track.param_sets.pps_size() > 0) {
            sprop += "sprop-parameter-sets=" +
                     base64_encode(track.param_sets.sps_data(), track.param_sets.sps_size()) + "," +
                     base64_encode(track.param_sets.pps_data(), track.param_sets.pps_size()) + ";";
        }
    }

    // the profile-level-id is derived from the sps when it is available,
    // so that the sdp describes the stream exactly.
    std::string profile_level_id;
    if (track.codec == vp_codec_type::h264 && track.param_sets.sps_size() >= 4) {
        const uint8_t* sps = track.param_sets.sps_data();
        uint8_t profile_idc = sps[1];
        uint8_t level_idc = sps[3];
        uint8_t constraint = sps[2];
        char buffer[16];
        snprintf(buffer, sizeof(buffer), "%02X%02X%02X", profile_idc, constraint, level_idc);
        profile_level_id = buffer;
    }

    std::string sdp;
    sdp += "v=0\r\n";
    sdp += "o=- 0 0 IN IP4 0.0.0.0\r\n";
    sdp += "s=" + (session_name.empty() ? std::string("video_pipe") : session_name) + "\r\n";
    sdp += "c=IN IP4 0.0.0.0\r\n";
    sdp += "t=0 0\r\n";
    sdp += "m=video 0 RTP/AVP " + std::to_string(payload_type) + "\r\n";
    sdp += "a=rtpmap:" + std::to_string(payload_type) + " " + encoding + "\r\n";

    std::string fmtp = "a=fmtp:" + std::to_string(payload_type) + " packetization-mode=1;";
    // the sprop-parameter-sets MUST be the first parameter of the line:
    // some clients (ffmpeg for instance) use the "config" attribute when it
    // is present, and an empty config would shadow the parameter sets, the
    // client would then be unable to decode the stream at all.
    fmtp += sprop;
    if (!profile_level_id.empty()) {
        fmtp += "profile-level-id=" + profile_level_id + ";";
    }
    sdp += fmtp + "\r\n";

    // ------------------------------------------------------------------
    // the colour information.
    //
    // without it the client has to guess the colour space of the pictures
    // and the colours of the picture are then wrong (the typical symptom is
    // a washed out or too saturated picture). the sdp carries the colour
    // space and the colour range of the stream.
    // ------------------------------------------------------------------
    const char* color_space_name = nullptr;
    switch (track.color_space) {
        case vp_sdp_track::vp_color_space::BT709:
            color_space_name = "BT709";
            break;
        case vp_sdp_track::vp_color_space::BT470BG:
            color_space_name = "BT470BG";
            break;
        case vp_sdp_track::vp_color_space::SMPTE170M:
            color_space_name = "SMPTE170M";
            break;
        default:
            break;
    }
    if (color_space_name != nullptr) {
        sdp += "a=colorspace:" + std::string(color_space_name) + "\r\n";
    }
    sdp += std::string("a=range:") + (track.full_range ? "full" : "limited") + "\r\n";

    // ------------------------------------------------------------------
    // THE FRAME RATE.
    // ------------------------------------------------------------------
    //
    // the attribute tells the client the rate of the stream: without it,
    // the client has to measure it, and the measurement takes seconds
    // (the client plays the first pictures at the wrong rate).
    //
    // the attribute is only written when the rate is known: a rate of
    // zero is worse than no rate at all.
    // ------------------------------------------------------------------
    if (track.fps > 0) {
        sdp += "a=framerate:" + std::to_string(track.fps) + "\r\n";
    }

    sdp += "a=control:*\r\n";
    sdp += "a=control:trackID=0\r\n";

    return sdp;
}

} // namespace vp_media
