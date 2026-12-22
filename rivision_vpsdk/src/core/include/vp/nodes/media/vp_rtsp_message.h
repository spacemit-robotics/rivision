#pragma once

#include <cstdint>
#include <string>
#include <vector>
#include <map>

#include "vp/nodes/media/vp_media_common.h"

/*
* ############################################################################
* vp_rtsp_message.h
*
* rtsp (rfc 2326) message level primitives.
*
* this layer knows nothing about sockets: it only parses and builds the
* textual rtsp messages and the sdp payloads. the transport lives in
* vp_rtsp_client / vp_rtsp_server.
* ############################################################################
*/

namespace vp_media {

// ---------------------------------------------------------------------------
// url parsing
// ---------------------------------------------------------------------------

// a parsed rtsp url.
struct vp_rtsp_url {
    std::string scheme = "rtsp";
    std::string user;
    std::string password;
    std::string host;
    int port = 554;
    std::string path = "/";

    // the url rewritten without the credentials, used in the rtsp requests.
    std::string without_credentials() const;

    // the full url with the credentials, used to open the socket.
    std::string full() const;
};

// parse an rtsp url such as `rtsp://user:pass@host:554/path`.
// returns false when the url is malformed.
bool parse_rtsp_url(const std::string& url, vp_rtsp_url& out);

// ---------------------------------------------------------------------------
// request / response parsing
// ---------------------------------------------------------------------------

// a parsed rtsp request (received by the server side).
struct vp_rtsp_request {
    std::string method;
    std::string uri;
    std::string version = "RTSP/1.0";
    int cseq = 0;
    std::map<std::string, std::string> headers;  // keys are lower case
    std::string body;

    // get a header value, returns an empty string when absent.
    std::string header(const std::string& name) const;
};

// a parsed rtsp response (received by the client side).
struct vp_rtsp_response {
    int status_code = 0;
    std::string reason_phrase;
    std::string version = "RTSP/1.0";
    int cseq = 0;
    std::map<std::string, std::string> headers;  // keys are lower case
    std::string body;

    // get a header value, returns an empty string when absent.
    std::string header(const std::string& name) const;

    // true when the status code is in the 2xx range.
    bool ok() const { return status_code >= 200 && status_code < 300; }
};

// parse an rtsp request from a text buffer.
// returns false when the message is malformed.
bool parse_rtsp_request(const std::string& text, vp_rtsp_request& out);

// parse an rtsp response from a text buffer.
// returns false when the message is malformed.
bool parse_rtsp_response(const std::string& text, vp_rtsp_response& out);

// check whether a buffer holds a complete rtsp message (headers + body).
// when complete, the length of the message is written to out_length.
bool is_rtsp_message_complete(const std::string& buffer, size_t& out_length);

// build an rtsp request text.
std::string build_rtsp_request(const std::string& method,
                               const std::string& uri,
                               int cseq,
                               const std::vector<std::pair<std::string, std::string>>& headers = {});

// build an rtsp response text.
std::string build_rtsp_response(int status_code,
                                 const std::string& reason_phrase,
                                 int cseq,
                                 const std::vector<std::pair<std::string, std::string>>& headers = {},
                                 const std::string& body = "");

// ---------------------------------------------------------------------------
// transport header
// ---------------------------------------------------------------------------

// the transport parameters negotiated for one rtp session.
struct vp_rtsp_transport {
    // true when the rtp packets travel over the interleaved tcp channel.
    bool interleaved = true;
    // the interleaved channel numbers, only meaningful when interleaved.
    int rtp_channel = 0;
    int rtcp_channel = 1;
    // the peer ports, only meaningful for udp.
    //
    // `server_rtp_port` and `server_rtcp_port` are the ports announced by the
    // server, `client_rtp_port` and `client_rtcp_port` are the ports
    // announced by the client.
    int server_rtp_port = 0;
    int server_rtcp_port = 0;
    int client_rtp_port = 0;
    int client_rtcp_port = 0;
};

// parse a `Transport:` header value.
// returns false when the header cannot be understood.
bool parse_transport_header(const std::string& value, vp_rtsp_transport& out);

// ---------------------------------------------------------------------------
// sdp
// ---------------------------------------------------------------------------

// one media track described by an sdp.
struct vp_sdp_track {
    int track_id = -1;
    vp_codec_type codec = vp_codec_type::unknown;
    int width = 0;
    int height = 0;
    int fps = 0;
    int payload_type = 96;
    std::string control;         // the a=control attribute
    vp_param_sets param_sets;    // the parameter sets carried by the sdp
    bool param_sets_ready = false;

    // the colour space of the pictures.
    // it is declared in the sdp so that the clients do not have to guess it:
    // a client that guesses it renders the picture with the wrong colours.
    enum class vp_color_space {
        UNSPECIFIED = 0,
        BT709 = 1,
        BT470BG = 2,
        SMPTE170M = 3,
    };
    vp_color_space color_space = vp_color_space::UNSPECIFIED;
    // the colour range of the pictures (limited or full).
    bool full_range = false;
};

// the parsed content of an sdp document.
struct vp_sdp_info {
    std::vector<vp_sdp_track> tracks;

    // find the first video track.
    const vp_sdp_track* find_video_track() const;
};

// parse an sdp document.
// returns false when the document is malformed.
bool parse_sdp(const std::string& sdp, vp_sdp_info& out);

// build an sdp document for a single video track.
// the parameter sets are embedded as sprop-parameter-sets so that a client
// joining the stream later is able to decode the stream from the very first
// packet.
std::string build_sdp(const std::string& session_name,
                      const vp_sdp_track& track,
                      int rtp_port = 0,
                      bool interleaved = true);

} // namespace vp_media
