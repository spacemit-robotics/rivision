package server

import (
	"context"
	"encoding/xml"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	// WS-Discovery multicast address and port.
	wsDiscoveryAddr = "239.255.255.250:3702"
	// Maximum UDP packet size.
	maxUDPSize = 8192
)

// DiscoveryResponder responds to WS-Discovery probe requests.
type DiscoveryResponder struct {
	server    *Server
	conn      *net.UDPConn
	iface     *net.Interface
	running   bool
	mu        sync.Mutex
	stopCh    chan struct{}
	localAddr string
}

// DiscoveryResponderOptions contains options for the discovery responder.
type DiscoveryResponderOptions struct {
	// NetworkInterface specifies the network interface to use.
	// If empty, the system will choose the default interface.
	NetworkInterface string
}

// NewDiscoveryResponder creates a new WS-Discovery responder.
func NewDiscoveryResponder(server *Server, opts *DiscoveryResponderOptions) (*DiscoveryResponder, error) {
	if opts == nil {
		opts = &DiscoveryResponderOptions{}
	}

	dr := &DiscoveryResponder{
		server: server,
		stopCh: make(chan struct{}),
	}

	// Resolve network interface if specified
	if opts.NetworkInterface != "" {
		iface, err := net.InterfaceByName(opts.NetworkInterface)
		if err != nil {
			return nil, fmt.Errorf("failed to get interface %s: %w", opts.NetworkInterface, err)
		}
		dr.iface = iface
	}

	// Detect local IP for responses
	dr.localAddr = detectLocalIP()
	if dr.localAddr == "" {
		dr.localAddr = "127.0.0.1"
	}

	return dr, nil
}

// Start begins listening for WS-Discovery probe requests.
func (dr *DiscoveryResponder) Start(ctx context.Context) error {
	dr.mu.Lock()
	defer dr.mu.Unlock()

	if dr.running {
		return fmt.Errorf("discovery responder already running")
	}

	// Parse multicast address
	addr, err := net.ResolveUDPAddr("udp4", wsDiscoveryAddr)
	if err != nil {
		return fmt.Errorf("failed to resolve multicast address: %w", err)
	}

	// Listen on multicast address
	conn, err := net.ListenMulticastUDP("udp4", dr.iface, addr)
	if err != nil {
		return fmt.Errorf("failed to listen on multicast: %w", err)
	}

	dr.conn = conn
	dr.running = true

	// Start responder goroutine
	go dr.run(ctx)

	return nil
}

// Stop stops the discovery responder.
func (dr *DiscoveryResponder) Stop() error {
	dr.mu.Lock()
	defer dr.mu.Unlock()

	if !dr.running {
		return nil
	}

	close(dr.stopCh)
	if dr.conn != nil {
		_ = dr.conn.Close()
	}
	dr.running = false

	return nil
}

func (dr *DiscoveryResponder) run(ctx context.Context) {
	buffer := make([]byte, maxUDPSize)

	for {
		select {
		case <-ctx.Done():
			return
		case <-dr.stopCh:
			return
		default:
			// Set read deadline to allow periodic checks
			_ = dr.conn.SetReadDeadline(time.Now().Add(1 * time.Second))

			n, remoteAddr, err := dr.conn.ReadFromUDP(buffer)
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					continue
				}
				// Connection closed or other error
				return
			}

			// Process probe request
			go dr.handleProbe(buffer[:n], remoteAddr)
		}
	}
}

func (dr *DiscoveryResponder) handleProbe(data []byte, remoteAddr *net.UDPAddr) {
	// Parse probe request
	probe, err := parseProbeRequest(data)
	if err != nil {
		return // Ignore invalid requests
	}

	// Check if this is an ONVIF probe
	if !isONVIFProbe(probe) {
		return
	}

	// Build and send response
	response := dr.buildProbeMatch(probe.MessageID)

	// Send response to the remote address
	conn, err := net.DialUDP("udp4", nil, remoteAddr)
	if err != nil {
		return
	}
	defer conn.Close()

	_, _ = conn.Write([]byte(response))
}

// ProbeRequest represents a WS-Discovery probe request.
type ProbeRequest struct {
	MessageID string
	Types     string
}

func parseProbeRequest(data []byte) (*ProbeRequest, error) {
	// Simple XML parsing for probe request
	type envelope struct {
		Header struct {
			MessageID string `xml:"MessageID"`
		} `xml:"Header"`
		Body struct {
			Probe struct {
				Types string `xml:"Types"`
			} `xml:"Probe"`
		} `xml:"Body"`
	}

	var env envelope
	if err := xml.Unmarshal(data, &env); err != nil {
		return nil, err
	}

	return &ProbeRequest{
		MessageID: env.Header.MessageID,
		Types:     env.Body.Probe.Types,
	}, nil
}

func isONVIFProbe(probe *ProbeRequest) bool {
	// Check if the probe is for ONVIF devices
	types := strings.ToLower(probe.Types)
	return strings.Contains(types, "networkvideotransmitter") ||
		strings.Contains(types, "device") ||
		probe.Types == "" // Empty types means probe for all devices
}

func (dr *DiscoveryResponder) buildProbeMatch(messageID string) string {
	// Generate unique IDs
	relatesTo := messageID
	if !strings.HasPrefix(relatesTo, "uuid:") {
		relatesTo = messageID
	}

	responseID := fmt.Sprintf("uuid:%d", time.Now().UnixNano())
	endpointRef := fmt.Sprintf("urn:uuid:rivision-onvif-sim-%d", time.Now().Unix())

	// Build XAddrs (device service URL)
	port := dr.server.config.Port
	xaddrs := fmt.Sprintf("http://%s:%d%s/device_service", dr.localAddr, port, dr.server.config.BasePath)

	// Build scopes
	scopes := []string{
		"onvif://www.onvif.org/type/video_encoder",
		"onvif://www.onvif.org/type/ptz",
		fmt.Sprintf("onvif://www.onvif.org/name/%s", dr.server.config.DeviceInfo.Model),
		fmt.Sprintf("onvif://www.onvif.org/hardware/%s", dr.server.config.DeviceInfo.HardwareID),
	}

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" 
            xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing"
            xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery">
    <s:Header>
        <a:Action s:mustUnderstand="1">http://schemas.xmlsoap.org/ws/2005/04/discovery/ProbeMatches</a:Action>
        <a:MessageID>%s</a:MessageID>
        <a:RelatesTo>%s</a:RelatesTo>
        <a:To s:mustUnderstand="1">http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:To>
    </s:Header>
    <s:Body>
        <d:ProbeMatches>
            <d:ProbeMatch>
                <a:EndpointReference>
                    <a:Address>%s</a:Address>
                </a:EndpointReference>
                <d:Types>dn:NetworkVideoTransmitter</d:Types>
                <d:Scopes>%s</d:Scopes>
                <d:XAddrs>%s</d:XAddrs>
                <d:MetadataVersion>1</d:MetadataVersion>
            </d:ProbeMatch>
        </d:ProbeMatches>
    </s:Body>
</s:Envelope>`,
		responseID,
		relatesTo,
		endpointRef,
		strings.Join(scopes, " "),
		xaddrs,
	)
}

// detectLocalIP detects the local IP address.
func detectLocalIP() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}

	for _, iface := range interfaces {
		// Skip loopback and down interfaces
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}

		// Skip virtual interfaces
		name := iface.Name
		if len(name) < 3 {
			continue
		}
		prefix := name[:3]
		if prefix != "eth" && prefix != "enp" && prefix != "wla" && prefix != "wlp" && prefix != "ens" {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil {
				return ipnet.IP.String()
			}
		}
	}

	return ""
}
