/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    onvif.go
 * @Brief     :    Real ONVIF SOAP client for RTSP URL resolution.
 *                 Implements WS-UsernameToken authentication and GetStreamUri
 *                 per ONVIF Media Service v2.0 spec.
 *                 Reference: onvif-go (tools/rivision_sim/onvif-go)
 *------------------------------------------------------------------------------
 */
package api

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"time"
)

// onvifClient is a minimal ONVIF Media service client.
type onvifClient struct {
	endpoint  string
	username  string
	password  string
	timeout   time.Duration
}

// newOnvifClient creates an ONVIF client for the given device host/port.
func newOnvifClient(host string, port int, username, password string) *onvifClient {
	if port == 0 {
		port = 80
	}
	return &onvifClient{
		endpoint: fmt.Sprintf("http://%s:%d/onvif/media_service", host, port),
		username: username,
		password: password,
		timeout:  10 * time.Second,
	}
}

// ResolveStreamURI calls ONVIF GetStreamUri and returns the RTSP URL.
// It first calls GetProfiles to get a profile token, then GetStreamUri.
// Falls back to "Streaming/Channels/101" profile token if GetProfiles fails.
func (c *onvifClient) ResolveStreamURI(ctx context.Context) (string, error) {
	// Try to get a profile token first
	profileToken, err := c.getFirstProfileToken(ctx)
	if err != nil {
		// Fallback: use well-known profile token for common cameras
		profileToken = "Streaming/Channels/101"
	}

	return c.getStreamURI(ctx, profileToken)
}

// getFirstProfileToken calls GetProfiles and returns the first profile's token.
func (c *onvifClient) getFirstProfileToken(ctx context.Context) (string, error) {
	// Build GetProfiles SOAP request
	body := `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:trt="http://www.onvif.org/ver10/media/wsdl">
<s:Header>` + c.createSecurityHeader() + `</s:Header>
<s:Body>
<trt:GetProfiles/>
</s:Body>
</s:Envelope>`

	respBody, err := c.doSOAP(ctx, body)
	if err != nil {
		return "", fmt.Errorf("GetProfiles failed: %w", err)
	}

	// Parse profile tokens from response
	token := extractXMLValue(respBody, "Profiles", "token")
	if token == "" {
		// Try alternative: find any Token element
		token = extractXMLValueBetween(respBody, "<", "token>")
	}
	return token, nil
}

// getStreamURI calls GetStreamUri for the given profile token.
func (c *onvifClient) getStreamURI(ctx context.Context, profileToken string) (string, error) {
	// Build GetStreamUri SOAP request
	body := `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:trt="http://www.onvif.org/ver10/media/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema">
<s:Header>` + c.createSecurityHeader() + `</s:Header>
<s:Body>
<trt:GetStreamUri>
<trt:StreamSetup>
<tt:Stream>RTP-Unicast</tt:Stream>
<tt:Transport>
<tt:Protocol>RTSP</tt:Protocol>
</tt:Transport>
</trt:StreamSetup>
<trt:ProfileToken>` + xmlEscape(profileToken) + `</trt:ProfileToken>
</trt:GetStreamUri>
</s:Body>
</s:Envelope>`

	respBody, err := c.doSOAP(ctx, body)
	if err != nil {
		return "", fmt.Errorf("GetStreamUri failed: %w", err)
	}

	// Extract URI from response
	uri := extractXMLValue(respBody, "tt:Uri", "")
	if uri == "" {
		uri = extractXMLValue(respBody, "Uri", "")
	}
	if uri == "" {
		return "", fmt.Errorf("no URI in GetStreamUri response")
	}

	return uri, nil
}

// createSecurityHeader generates WS-UsernameToken SOAP header.
func (c *onvifClient) createSecurityHeader() string {
	if c.username == "" {
		return ""
	}
	nonceBytes := make([]byte, 16)
	rand.Read(nonceBytes)
	nonce := base64.StdEncoding.EncodeToString(nonceBytes)
	created := time.Now().UTC().Format(time.RFC3339)

	// Password digest = Base64(SHA1(nonce + created + password))
	h := sha1.New()
	h.Write(nonceBytes)
	h.Write([]byte(created))
	h.Write([]byte(c.password))
	digest := base64.StdEncoding.EncodeToString(h.Sum(nil))

	return fmt.Sprintf(`<wsse:Security xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd" xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd" s:mustUnderstand="true">
<wsse:UsernameToken>
<wsse:Username>%s</wsse:Username>
<wsse:Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">%s</wsse:Password>
<wsse:Nonce EncodingType="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-soap-message-security-1.0#Base64Binary">%s</wsse:Nonce>
<wsu:Created>%s</wsu:Created>
</wsse:UsernameToken>
</wsse:Security>`, xmlEscape(c.username), digest, nonce, created)
}

// doSOAP sends a SOAP request and returns the response body.
func (c *onvifClient) doSOAP(ctx context.Context, body string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", c.endpoint, bytes.NewBufferString(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
	req.Header.Set("SOAPAction", "http://www.onvif.org/ver10/media/wsdl/GetProfiles")

	httpClient := &http.Client{Timeout: c.timeout}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ONVIF HTTP %d: %s", resp.StatusCode, string(bodyBytes))
	}

	return io.ReadAll(resp.Body)
}

// extractXMLValue extracts a value from XML by tag name.
func extractXMLValue(xmlData []byte, tagName, xmlns string) string {
	var start, end int
	inQuote := false

	for i := 0; i < len(xmlData); i++ {
		if xmlData[i] == '"' || xmlData[i] == '\'' {
			inQuote = !inQuote
		}
		if xmlData[i] == '<' && !inQuote {
			// Check if this is the tag we want
			remaining := string(xmlData[i:])
			if len(remaining) > len(tagName)+2 && remaining[1:len(tagName)+1] == tagName {
				// Find closing '>'
				j := i + 1
				for j < len(xmlData) && xmlData[j] != '>' {
					j++
				}
				if j < len(xmlData) {
					start = j + 1
					// Find the end tag
					endTag := "</" + tagName + ">"
					endIdx := bytes.Index(xmlData[start:], []byte(endTag))
					if endIdx >= 0 {
						end = start + endIdx
						val := string(xmlData[start:end])
						// Trim whitespace
						for len(val) > 0 && (val[0] == ' ' || val[0] == '\n' || val[0] == '\r' || val[0] == '\t') {
							val = val[1:]
						}
						return val
					}
				}
			}
		}
	}
	return ""
}

// extractXMLValueBetween extracts text between two markers.
func extractXMLValueBetween(xmlData []byte, startMarker, endMarker string) string {
	idx := bytes.Index(xmlData, []byte(endMarker))
	if idx < 0 {
		return ""
	}
	// Go backwards to find the opening tag
	start := idx - 1
	for start >= 0 && xmlData[start] != '<' {
		start--
	}
	if start < 0 {
		return ""
	}
	val := string(xmlData[start+1 : idx])
	// Remove the tag name part
	for len(val) > 0 && val[0] != '>' {
		val = val[1:]
	}
	if len(val) > 0 {
		val = val[1:]
	}
	return val
}

// xmlEscape escapes special XML characters.
func xmlEscape(s string) string {
	var buf bytes.Buffer
	for _, r := range s {
		switch r {
		case '<':
			buf.WriteString("&lt;")
		case '>':
			buf.WriteString("&gt;")
		case '&':
			buf.WriteString("&amp;")
		case '"':
			buf.WriteString("&quot;")
		case '\'':
			buf.WriteString("&apos;")
		default:
			buf.WriteRune(r)
		}
	}
	return buf.String()
}
