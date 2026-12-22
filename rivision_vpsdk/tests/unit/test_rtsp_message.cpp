// ---------------------------------------------------------------------------
// test_rtsp_message.cpp -- the unit tests of the messages of the rtsp.
//
// ---------------------------------------------------------------------------
// WHY THESE TESTS MATTER:
//
// the rtsp is a TEXT protocol, and a text protocol fails in a way that
// is silent: a header that is parsed with the wrong case, a content
// length that is wrong, a transport header that is not understood, and
// the connection simply hangs.
//
// the tests below cover the parsing of the whole vocabulary that the sdk
// speaks: the url, the requests, the responses, the transport header and
// the sdp.
// ---------------------------------------------------------------------------

#include <gtest/gtest.h>

#include <string>

#include "vp/nodes/media/vp_media_common.h"
#include "vp/nodes/media/vp_rtsp_message.h"

using vp_media::vp_codec_type;

// ---------------------------------------------------------------------------
// the url.
// ---------------------------------------------------------------------------

TEST(RtspMessage, ParseUrlWithCredentials) {
    vp_media::vp_rtsp_url url;
    ASSERT_TRUE(vp_media::parse_rtsp_url("rtsp://admin:secret@10.5.90.121:8554/cam1", url));

    EXPECT_EQ(url.scheme, "rtsp");
    EXPECT_EQ(url.user, "admin");
    EXPECT_EQ(url.password, "secret");
    EXPECT_EQ(url.host, "10.5.90.121");
    EXPECT_EQ(url.port, 8554);
    EXPECT_EQ(url.path, "/cam1");
}

TEST(RtspMessage, ParseUrlWithoutCredentials) {
    vp_media::vp_rtsp_url url;
    ASSERT_TRUE(vp_media::parse_rtsp_url("rtsp://camera.local/live", url));

    EXPECT_TRUE(url.user.empty());
    EXPECT_TRUE(url.password.empty());
    EXPECT_EQ(url.host, "camera.local");
    // the default port of the rtsp.
    EXPECT_EQ(url.port, 554);
    EXPECT_EQ(url.path, "/live");
}

TEST(RtspMessage, ParseUrlWithoutAPathGivesTheRoot) {
    vp_media::vp_rtsp_url url;
    ASSERT_TRUE(vp_media::parse_rtsp_url("rtsp://camera.local", url));
    EXPECT_EQ(url.path, "/");
}

TEST(RtspMessage, ParseUrlRejectsAMalformedUrl) {
    vp_media::vp_rtsp_url url;
    EXPECT_FALSE(vp_media::parse_rtsp_url("", url));
    EXPECT_FALSE(vp_media::parse_rtsp_url("rtsp://", url));
    // a host without a name is not a url.
    EXPECT_FALSE(vp_media::parse_rtsp_url("rtsp://:8554/cam1", url));
    // a port that is out of range is not a url.
    EXPECT_FALSE(vp_media::parse_rtsp_url("rtsp://camera.local:0/cam1", url));
    EXPECT_FALSE(vp_media::parse_rtsp_url("rtsp://camera.local:70000/cam1", url));
}

TEST(RtspMessage, UrlWithoutCredentialsHidesThePassword) {
    vp_media::vp_rtsp_url url;
    ASSERT_TRUE(vp_media::parse_rtsp_url("rtsp://admin:secret@10.5.90.121:8554/cam1", url));

    // the url that goes in the requests must NOT carry the password: the
    // requests are logged.
    const std::string without = url.without_credentials();
    EXPECT_EQ(without.find("secret"), std::string::npos);
    EXPECT_EQ(without.find("admin"), std::string::npos);
    EXPECT_NE(without.find("10.5.90.121"), std::string::npos);

    // the full url keeps them: it is the one that opens the socket.
    EXPECT_NE(url.full().find("secret"), std::string::npos);
}

// ---------------------------------------------------------------------------
// the requests.
// ---------------------------------------------------------------------------

TEST(RtspMessage, ParseRequest) {
    const std::string text =
        "DESCRIBE rtsp://10.5.90.121:8554/cam1 RTSP/1.0\r\n"
        "CSeq: 2\r\n"
        "Accept: application/sdp\r\n"
        "User-Agent: vpsdk\r\n"
        "\r\n";

    vp_media::vp_rtsp_request request;
    ASSERT_TRUE(vp_media::parse_rtsp_request(text, request));

    EXPECT_EQ(request.method, "DESCRIBE");
    EXPECT_EQ(request.uri, "rtsp://10.5.90.121:8554/cam1");
    EXPECT_EQ(request.version, "RTSP/1.0");
    EXPECT_EQ(request.cseq, 2);
    EXPECT_EQ(request.headers.at("accept"), "application/sdp");
    EXPECT_EQ(request.headers.at("user-agent"), "vpsdk");
}

TEST(RtspMessage, ParseRequestKeepsTheHeaderNamesInLowerCase) {
    const std::string text =
        "SETUP rtsp://10.5.90.121:8554/cam1 RTSP/1.0\r\n"
        "CSeq: 3\r\n"
        "Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n"
        "\r\n";

    vp_media::vp_rtsp_request request;
    ASSERT_TRUE(vp_media::parse_rtsp_request(text, request));

    // the headers are looked up in lower case, whatever the case of the
    // wire: a server that sends "Transport" must be understood.
    EXPECT_EQ(request.headers.at("transport"),
              "RTP/AVP/TCP;unicast;interleaved=0-1");
}

TEST(RtspMessage, ParseRequestRejectsAnEmptyText) {
    vp_media::vp_rtsp_request request;
    EXPECT_FALSE(vp_media::parse_rtsp_request("", request));
}

TEST(RtspMessage, BuildRequestCarriesTheCSeq) {
    const std::string request = vp_media::build_rtsp_request("DESCRIBE", "rtsp://h/c", 7);
    EXPECT_NE(request.find("DESCRIBE rtsp://h/c RTSP/1.0"), std::string::npos);
    EXPECT_NE(request.find("CSeq: 7"), std::string::npos);
    // a request always ends with the empty line.
    EXPECT_NE(request.find("\r\n\r\n"), std::string::npos);
}

TEST(RtspMessage, BuildRequestCarriesTheExtraHeaders) {
    const std::string request = vp_media::build_rtsp_request(
        "SETUP", "rtsp://h/c", 3,
        {{"Transport", "RTP/AVP/TCP;unicast;interleaved=0-1"}});

    EXPECT_NE(request.find("Transport: RTP/AVP/TCP;unicast;interleaved=0-1"),
              std::string::npos);
}

// ---------------------------------------------------------------------------
// the responses.
// ---------------------------------------------------------------------------

TEST(RtspMessage, ParseResponse) {
    const std::string text =
        "RTSP/1.0 200 OK\r\n"
        "CSeq: 2\r\n"
        "Session: 12345678\r\n"
        "Content-Type: application/sdp\r\n"
        "Content-Length: 5\r\n"
        "\r\n"
        "v=0\r\n";

    vp_media::vp_rtsp_response response;
    ASSERT_TRUE(vp_media::parse_rtsp_response(text, response));

    EXPECT_EQ(response.status_code, 200);
    EXPECT_EQ(response.cseq, 2);
    EXPECT_EQ(response.headers.at("session"), "12345678");
}

TEST(RtspMessage, ParseResponseOfAnError) {
    const std::string text =
        "RTSP/1.0 401 Unauthorized\r\n"
        "CSeq: 1\r\n"
        "\r\n";

    vp_media::vp_rtsp_response response;
    ASSERT_TRUE(vp_media::parse_rtsp_response(text, response));
    EXPECT_EQ(response.status_code, 401);
}

TEST(RtspMessage, BuildResponseCarriesTheStatus) {
    const std::string response = vp_media::build_rtsp_response(
        200, "OK", 2, {{"Content-Type", "application/sdp"}}, "");
    EXPECT_NE(response.find("RTSP/1.0 200 OK"), std::string::npos);
    EXPECT_NE(response.find("Content-Type: application/sdp"), std::string::npos);
    EXPECT_NE(response.find("CSeq: 2"), std::string::npos);
}

TEST(RtspMessage, BuildResponseCarriesTheBodyAndItsLength) {
    const std::string body = "v=0\r\n";
    const std::string response = vp_media::build_rtsp_response(
        200, "OK", 2, {{"Content-Type", "application/sdp"}}, body);

    EXPECT_NE(response.find("Content-Length: " + std::to_string(body.size())),
              std::string::npos);
    EXPECT_NE(response.find(body), std::string::npos);
}

// ---------------------------------------------------------------------------
// the completeness of a message.
// ---------------------------------------------------------------------------

TEST(RtspMessage, MessageIsCompleteWhenTheEmptyLineIsThere) {
    const std::string complete =
        "DESCRIBE rtsp://h/c RTSP/1.0\r\n"
        "CSeq: 1\r\n"
        "\r\n";

    size_t length = 0;
    EXPECT_TRUE(vp_media::is_rtsp_message_complete(complete, length));
    EXPECT_EQ(length, complete.size());
}

TEST(RtspMessage, MessageIsNotCompleteWithoutTheEmptyLine) {
    const std::string partial =
        "DESCRIBE rtsp://h/c RTSP/1.0\r\n"
        "CSeq: 1\r\n";

    size_t length = 0;
    EXPECT_FALSE(vp_media::is_rtsp_message_complete(partial, length));
}

TEST(RtspMessage, MessageIsNotCompleteOnAnEmptyBuffer) {
    size_t length = 0;
    EXPECT_FALSE(vp_media::is_rtsp_message_complete("", length));
}

// ---------------------------------------------------------------------------
// the transport header.
// ---------------------------------------------------------------------------

TEST(RtspMessage, ParseInterleavedTransport) {
    vp_media::vp_rtsp_transport transport;
    ASSERT_TRUE(vp_media::parse_transport_header(
        "RTP/AVP/TCP;unicast;interleaved=0-1", transport));

    EXPECT_TRUE(transport.interleaved);
    EXPECT_EQ(transport.rtp_channel, 0);
    EXPECT_EQ(transport.rtcp_channel, 1);
}

TEST(RtspMessage, ParseInterleavedTransportWithAnOffset) {
    vp_media::vp_rtsp_transport transport;
    ASSERT_TRUE(vp_media::parse_transport_header(
        "RTP/AVP/TCP;unicast;interleaved=2-3", transport));

    EXPECT_TRUE(transport.interleaved);
    EXPECT_EQ(transport.rtp_channel, 2);
    EXPECT_EQ(transport.rtcp_channel, 3);
}

TEST(RtspMessage, ParseUdpTransport) {
    vp_media::vp_rtsp_transport transport;
    ASSERT_TRUE(vp_media::parse_transport_header(
        "RTP/AVP;unicast;client_port=5000-5001;server_port=6000-6001", transport));

    EXPECT_FALSE(transport.interleaved);
    EXPECT_EQ(transport.client_rtp_port, 5000);
    EXPECT_EQ(transport.client_rtcp_port, 5001);
    EXPECT_EQ(transport.server_rtp_port, 6000);
    EXPECT_EQ(transport.server_rtcp_port, 6001);
}

TEST(RtspMessage, ParseTransportRejectsAnEmptyValue) {
    vp_media::vp_rtsp_transport transport;
    EXPECT_FALSE(vp_media::parse_transport_header("", transport));
}

// ---------------------------------------------------------------------------
// the transport header of a server that MISLABELS it.
//
// the problem: some cameras answer the SETUP of a TCP transport with
//
//     Transport: RTP/AVP;unicast;interleaved=0-1
//
// the "RTP/AVP" instead of the "RTP/AVP/TCP", but the "interleaved=0-1"
// says that the packets ARE interleaved in the rtsp connection.
//
// it is a violation of the rfc 2326, and the cameras of a board do it.
//
// why it matters: the client that asked for a TCP transport would read
// RAW rtp packets over the tcp socket, while the server sends the
// INTERLEAVED frames.  the reader never finds a frame, and the stream
// dies.
//
// the header that carries the "interleaved" parameter IS a tcp
// transport, whatever the name it is written with.
// ---------------------------------------------------------------------------

TEST(RtspMessage, AMislabelledTransportWithInterleavedIsTcp) {
    vp_media::vp_rtsp_transport transport;
    ASSERT_TRUE(vp_media::parse_transport_header(
        "RTP/AVP;unicast;interleaved=0-1", transport));

    EXPECT_TRUE(transport.interleaved);
    EXPECT_EQ(transport.rtp_channel, 0);
    EXPECT_EQ(transport.rtcp_channel, 1);
}

TEST(RtspMessage, AMislabelledTransportWithAnInterleavedOffsetIsTcp) {
    vp_media::vp_rtsp_transport transport;
    ASSERT_TRUE(vp_media::parse_transport_header(
        "RTP/AVP/UDP;unicast;interleaved=2-3", transport));

    EXPECT_TRUE(transport.interleaved);
    EXPECT_EQ(transport.rtp_channel, 2);
    EXPECT_EQ(transport.rtcp_channel, 3);
}

// the mislabelled header and a real one: the real one wins.
TEST(RtspMessage, ARealTcpTransportWinsOverAMislabelledOne) {
    vp_media::vp_rtsp_transport transport;
    ASSERT_TRUE(vp_media::parse_transport_header(
        "RTP/AVP;unicast;interleaved=0-1,RTP/AVP/TCP;unicast;interleaved=4-5",
        transport));

    EXPECT_TRUE(transport.interleaved);
    EXPECT_EQ(transport.rtp_channel, 4);
    EXPECT_EQ(transport.rtcp_channel, 5);
}

// a udp transport WITHOUT the interleaved parameter stays udp: the fix
// must not break the cameras that answer correctly.
TEST(RtspMessage, ARealUdpTransportStaysUdp) {
    vp_media::vp_rtsp_transport transport;
    ASSERT_TRUE(vp_media::parse_transport_header(
        "RTP/AVP;unicast;client_port=5000-5001;server_port=6000-6001",
        transport));

    EXPECT_FALSE(transport.interleaved);
    EXPECT_EQ(transport.client_rtp_port, 5000);
    EXPECT_EQ(transport.server_rtp_port, 6000);
}

// ---------------------------------------------------------------------------
// the sdp.
// ---------------------------------------------------------------------------

TEST(RtspMessage, ParseSdpWithOneVideoTrack) {
    const std::string sdp =
        "v=0\r\n"
        "o=- 0 0 IN IP4 127.0.0.1\r\n"
        "s=Test\r\n"
        "c=IN IP4 0.0.0.0\r\n"
        "t=0 0\r\n"
        "m=video 0 RTP/AVP 96\r\n"
        "a=rtpmap:96 H264/90000\r\n"
        "a=control:trackID=0\r\n"
        "a=framerate:25\r\n"
        "sprop-parameter-sets=Z0IAH5WoFAFuQA==,aM48gA==\r\n"
        "\r\n";

    vp_media::vp_sdp_info info;
    ASSERT_TRUE(vp_media::parse_sdp(sdp, info));

    ASSERT_EQ(info.tracks.size(), 1u);
    const auto* track = info.find_video_track();
    ASSERT_NE(track, nullptr);
    EXPECT_EQ(track->codec, vp_codec_type::h264);
    EXPECT_EQ(track->payload_type, 96);
    EXPECT_EQ(track->fps, 25);
    EXPECT_EQ(track->control, "trackID=0");
}

TEST(RtspMessage, ParseSdpRejectsAnEmptyDocument) {
    vp_media::vp_sdp_info info;
    EXPECT_FALSE(vp_media::parse_sdp("", info));
}

TEST(RtspMessage, ParseSdpWithoutAVideoTrackHasNoVideoTrack) {
    const std::string sdp =
        "v=0\r\n"
        "o=- 0 0 IN IP4 127.0.0.1\r\n"
        "s=Test\r\n"
        "m=audio 0 RTP/AVP 97\r\n"
        "a=rtpmap:97 MPEG4-GENERIC/44100\r\n"
        "\r\n";

    vp_media::vp_sdp_info info;
    // the document is a valid sdp, but it carries no video.
    const bool parsed = vp_media::parse_sdp(sdp, info);
    if (parsed) {
        EXPECT_EQ(info.find_video_track(), nullptr);
    }
}

TEST(RtspMessage, BuildSdpCarriesTheParameterSets) {
    vp_media::vp_sdp_track track;
    track.track_id = 0;
    track.codec = vp_codec_type::h264;
    track.width = 1920;
    track.height = 1080;
    track.fps = 25;
    track.payload_type = 96;
    track.control = "trackID=0";

    const uint8_t sps[] = {0x67, 0x42, 0xC0, 0x1F};
    const uint8_t pps[] = {0x68, 0xCE, 0x38, 0x80};
    track.param_sets.set_sps(sps, sizeof(sps));
    track.param_sets.set_pps(pps, sizeof(pps));
    track.param_sets_ready = true;

    const std::string sdp = vp_media::build_sdp("vpsdk", track);

    EXPECT_NE(sdp.find("m=video"), std::string::npos);
    EXPECT_NE(sdp.find("a=rtpmap:96 H264/90000"), std::string::npos);
    // the parameter sets are in the sdp: a client that joins in the middle
    // of a gop is able to decode from its very first packet.
    EXPECT_NE(sdp.find("sprop-parameter-sets="), std::string::npos);

    // and the sdp that was built is parseable again.
    vp_media::vp_sdp_info info;
    EXPECT_TRUE(vp_media::parse_sdp(sdp, info));
    ASSERT_EQ(info.tracks.size(), 1u);
    EXPECT_TRUE(info.tracks[0].param_sets_ready);
}
