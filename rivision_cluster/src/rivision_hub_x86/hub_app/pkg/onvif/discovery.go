/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    discovery.go
 * @Brief     :    ONVIF WS-Discovery and SOAP client for device information.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package onvif provides ONVIF device discovery.
package onvif

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Discovery provides ONVIF device discovery via WS-Discovery.
type Discovery struct {
	cfg *Config

	mu      sync.RWMutex
	devices map[string]*Device
	sock    *net.UDPConn
	running bool
}

// Config holds ONVIF discovery configuration.
type Config struct {
	DiscoveryTimeout time.Duration
	LocalAddr        string
	OnvifPort        int
}

// Device represents a discovered ONVIF device.
type Device struct {
	ID           string // Endpoint reference
	XAddrs       string // Device address
	Types        string // Device types
	Scopes       string // Device scopes
	IP           string
	Manufacturer string
	Model        string
	Username     string
	Password     string
}

// GetDeviceInfoResult holds device information.
type GetDeviceInfoResult struct {
	Manufacturer    string
	Model           string
	FirmwareVersion string
	SerialNumber    string
	HardwareID      string
}

// GetProfilesResult holds media profiles.
type GetProfilesResult struct {
	Profiles []Profile
}

// Profile represents a media profile.
type Profile struct {
	Name         string
	Token        string
	VideoSource  *VideoSourceConfig
	VideoEncoder *VideoEncoderConfig
}

// VideoSourceConfig holds video source configuration.
type VideoSourceConfig struct {
	Token       string
	SourceToken string
}

// VideoEncoderConfig holds video encoder configuration.
type VideoEncoderConfig struct {
	Token      string
	Encoding   string
	Resolution Resolution
	Quality    float64
	FrameRate  float64
	Bitrate    int
}

// Resolution represents video resolution.
type Resolution struct {
	Width  int
	Height int
}

// GetStreamUriResult holds stream URI.
type GetStreamUriResult struct {
	URI            string
	InvalidTimeout string
}

// NewDiscovery creates a new ONVIF discovery instance.
func NewDiscovery(cfg *Config) *Discovery {
	if cfg == nil {
		cfg = &Config{
			DiscoveryTimeout: 5 * time.Second,
			OnvifPort:        80,
		}
	}

	return &Discovery{
		cfg:     cfg,
		devices: make(map[string]*Device),
	}
}

// Discover probes the network for ONVIF devices.
func (d *Discovery) Discover(ctx context.Context) ([]*Device, error) {
	slog.Info("ONVIF discovery starting")

	// Create UDP multicast socket
	addr, err := net.ResolveUDPAddr("udp", "239.255.255.250:3702")
	if err != nil {
		return nil, fmt.Errorf("resolve multicast address: %w", err)
	}

	conn, err := net.ListenUDP("udp", &net.UDPAddr{
		IP:   net.IPv4zero,
		Port: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("listen UDP: %w", err)
	}
	defer conn.Close()

	d.sock = conn

	// Send probe message
	probe := buildProbeMessage()
	if _, err := conn.WriteToUDP([]byte(probe), addr); err != nil {
		return nil, fmt.Errorf("send probe: %w", err)
	}

	// Collect responses
	results := make([]*Device, 0)
	responses := make(chan *Device, 64)
	done := make(chan struct{})

	go func() {
		buf := make([]byte, 8192)
		for {
			select {
			case <-done:
				return
			default:
				conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				n, from, err := conn.ReadFromUDP(buf)
				if err != nil {
					if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
						continue
					}
					return
				}

				data := buf[:n]
				device := parseProbeMatch(data, from.String())
				if device != nil {
					responses <- device
				}
			}
		}
	}()

	// Wait for responses or timeout
	timeout := time.After(d.cfg.DiscoveryTimeout)
	for {
		select {
		case <-ctx.Done():
			close(done)
			return results, ctx.Err()
		case <-timeout:
			close(done)
			slog.Info("ONVIF discovery completed", "devices", len(results))
			return results, nil
		case device := <-responses:
			if device != nil {
				d.mu.Lock()
				if _, exists := d.devices[device.ID]; !exists {
					d.devices[device.ID] = device
					results = append(results, device)
				}
				d.mu.Unlock()
			}
		}
	}
}

// GetDeviceInfo retrieves device information from an ONVIF device.
func (d *Discovery) GetDeviceInfo(ctx context.Context, device *Device) (*GetDeviceInfoResult, error) {
	if device.XAddrs == "" {
		return nil, fmt.Errorf("device has no XAddrs")
	}

	body := `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">
  <s:Body xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema">
    <GetDeviceInfo xmlns="http://www.onvif.org/ver10/device/wsdl"/>
  </s:Body>
</s:Envelope>`

	result := &GetDeviceInfoResult{}
	if err := d.doSoapRequest(ctx, device, body, result, "GetDeviceInfoResponse"); err != nil {
		return nil, err
	}

	return result, nil
}

// GetProfiles retrieves media profiles from an ONVIF device.
func (d *Discovery) GetProfiles(ctx context.Context, device *Device) (*GetProfilesResult, error) {
	if device.XAddrs == "" {
		return nil, fmt.Errorf("device has no XAddrs")
	}

	body := `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">
  <s:Body xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema">
    <GetProfiles xmlns="http://www.onvif.org/ver10/media/wsdl"/>
  </s:Body>
</s:Envelope>`

	result := &GetProfilesResult{}
	if err := d.doSoapRequest(ctx, device, body, result, "GetProfilesResponse"); err != nil {
		return nil, err
	}

	return result, nil
}

// GetStreamUri retrieves stream URI for a profile.
func (d *Discovery) GetStreamUri(ctx context.Context, device *Device, profileToken string) (*GetStreamUriResult, error) {
	if device.XAddrs == "" {
		return nil, fmt.Errorf("device has no XAddrs")
	}

	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">
  <s:Body xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema">
    <GetStreamUri xmlns="http://www.onvif.org/ver10/media/wsdl">
      <StreamSetup>
        <Stream xmlns="http://www.onvif.org/ver10/schema">RTP-Unicast</Stream>
        <Transport xmlns="http://www.onvif.org/ver10/schema">
          <Protocol>RTSP</Protocol>
        </Transport>
      </StreamSetup>
      <ProfileToken>%s</ProfileToken>
    </GetStreamUri>
  </s:Body>
</s:Envelope>`, profileToken)

	result := &GetStreamUriResult{}
	if err := d.doSoapRequest(ctx, device, body, result, "GetStreamUriResponse"); err != nil {
		return nil, err
	}

	return result, nil
}

func (d *Discovery) doSoapRequest(ctx context.Context, device *Device, body string, result interface{}, responseTag string) error {
	// Parse device address
	addr := device.XAddrs
	if !strings.HasPrefix(addr, "http") {
		addr = "http://" + addr
	}
	if strings.HasSuffix(addr, "/") {
		addr = addr[:len(addr)-1]
	}

	url := addr + "/onvif/device_service"

	req, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
	req.Header.Set("SOAPAction", "")

	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}

	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	// Parse SOAP response
	if err := parseSoapResponse(respBody, result, responseTag); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}

	return nil
}

// Helper functions

func buildProbeMessage() string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<soap-env:Envelope xmlns:soap-env="http://www.w3.org/2003/05/soap-envelope" xmlns:soap-env-enc="http://www.w3.org/2003/05/soap-encoding">
  <soap-env:Header>
    <wsd:MessageID xmlns:wsd="http://schemas.xmlsoap.org/ws/2005/04/discovery">uuid:` + newUUID() + `</wsd:MessageID>
    <wsd:To xmlns:wsd="http://schemas.xmlsoap.org/ws/2005/04/discovery">urn:schemas-xmlsoap-org:ws:2005:04:discovery</wsd:To>
    <wsd:Action xmlns:wsd="http://schemas.xmlsoap.org/ws/2005/04/discovery">http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</wsd:Action>
  </soap-env:Header>
  <soap-env:Body>
    <wsd:Probe xmlns:wsd="http://schemas.xmlsoap.org/ws/2005/04/discovery">
      <wsd:Types>dn:NetworkVideoTransmitter</wsd:Types>
    </wsd:Probe>
  </soap-env:Body>
</soap-env:Envelope>`
}

func parseProbeMatch(data []byte, from string) *Device {
	// Simple parsing - extract key elements
	xmlStr := string(data)

	// Check if it's a ProbeMatch
	if !strings.Contains(xmlStr, "ProbeMatch") {
		return nil
	}

	device := &Device{
		IP: from,
	}

	// Extract EndpointReference
	if idx := strings.Index(xmlStr, "EndpointReference"); idx >= 0 {
		endIdx := strings.Index(xmlStr[idx:], "</EndpointReference>")
		if endIdx > 0 {
			refStr := xmlStr[idx : idx+endIdx]
			if addrIdx := strings.Index(refStr, "<Address>"); addrIdx > 0 {
				addrEnd := strings.Index(refStr[addrIdx:], "</Address>")
				if addrEnd > 0 {
					device.ID = strings.TrimSpace(refStr[addrIdx+8 : addrIdx+addrEnd])
				}
			}
		}
	}

	// Extract XAddrs
	if idx := strings.Index(xmlStr, "<XAddrs>"); idx >= 0 {
		endIdx := strings.Index(xmlStr[idx:], "</XAddrs>")
		if endIdx > 0 {
			device.XAddrs = strings.TrimSpace(xmlStr[idx+8 : idx+endIdx])
		}
	}

	// Extract Types
	if idx := strings.Index(xmlStr, "<Types>"); idx >= 0 {
		endIdx := strings.Index(xmlStr[idx:], "</Types>")
		if endIdx > 0 {
			device.Types = strings.TrimSpace(xmlStr[idx+7 : idx+endIdx])
		}
	}

	// Skip invalid entries
	if device.ID == "" || device.XAddrs == "" {
		return nil
	}

	return device
}

func parseSoapResponse(data []byte, result interface{}, expectedTag string) error {
	// Try to unmarshal the response body
	xmlStr := string(data)

	// Find the response tag
	startIdx := strings.Index(xmlStr, "<"+expectedTag)
	if startIdx < 0 {
		return fmt.Errorf("response tag not found: %s", expectedTag)
	}

	// Find matching close tag
	depth := 1
	pos := startIdx + len(expectedTag) + 1
	for depth > 0 && pos < len(xmlStr) {
		if xmlStr[pos:pos+2] == "</" {
			depth--
			pos += 2
		} else if xmlStr[pos:pos+1] == "<" {
			depth++
			pos++
		} else {
			pos++
		}
	}

	if depth > 0 {
		return fmt.Errorf("malformed XML response")
	}

	bodyStr := xmlStr[startIdx : pos-1]

	// Unmarshal
	if err := xml.Unmarshal([]byte(bodyStr), result); err != nil {
		// Try with envelope wrapper
		xmlStr := strings.Replace(string(data), `xmlns="http://www.onvif.org/ver10/schema"`, "", -1)
		xmlStr = strings.Replace(xmlStr, `xmlns:tds="http://www.onvif.org/ver10/device/wsdl"`, "", -1)
		xmlStr = strings.Replace(xmlStr, `xmlns:trt="http://www.onvif.org/ver10/media/wsdl"`, "", -1)
		if err := xml.Unmarshal([]byte(xmlStr), result); err != nil {
			return err
		}
	}

	return nil
}

func newUUID() string {
	// Simple UUID generation
	b := make([]byte, 16)
	for i := range b {
		b[i] = byte(time.Now().UnixNano() >> uint(i*8) & 0xFF)
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// List returns all discovered devices.
func (d *Discovery) List() []*Device {
	d.mu.RLock()
	defer d.mu.RUnlock()

	devices := make([]*Device, 0, len(d.devices))
	for _, device := range d.devices {
		devices = append(devices, device)
	}
	return devices
}
