/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    email_notifier.go
 * @Brief     :    Email notifier implementation using net/smtp for SMTP delivery.
 * @History   :
 *    2026-10-10 Initial implementation for Week 7 Notification Engine
 *------------------------------------------------------------------------------
 */

package notify

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"html/template"
	"log/slog"
	"net/smtp"
	"time"
)

// EmailNotifier sends notifications via SMTP email.
type EmailNotifier struct {
	// name identifies this notifier.
	name string
	// config holds SMTP and email settings.
	config EmailConfig
	// logger for structured logging.
	logger *slog.Logger
}

// EmailConfig holds email/SMTP configuration.
type EmailConfig struct {
	// SMTP settings
	SMTPHost     string
	SMTPPort     int
	Username     string
	Password     string
	FromAddress  string
	FromName     string
	// Security
	UseTLS       bool
	SkipVerify   bool
	// Delivery
	Timeout      time.Duration
	MaxRetries   int
	// Template
	TemplateDir  string
}

// DefaultEmailConfig returns sensible defaults.
func DefaultEmailConfig() EmailConfig {
	return EmailConfig{
		SMTPPort:    587,
		UseTLS:      true,
		Timeout:     30 * time.Second,
		MaxRetries:  3,
		FromName:    "VideoChat Alert",
	}
}

// NewEmailNotifier creates a new EmailNotifier with the given configuration.
func NewEmailNotifier(config EmailConfig, logger *slog.Logger) *EmailNotifier {
	if logger == nil {
		logger = slog.Default()
	}
	if config.Timeout == 0 {
		config.Timeout = 30 * time.Second
	}

	return &EmailNotifier{
		name:   string(ChannelEmail),
		config: config,
		logger: logger,
	}
}

// Name returns the notifier identifier.
func (n *EmailNotifier) Name() string {
	return n.name
}

// Send delivers a notification via email.
func (n *EmailNotifier) Send(notification *Notification) error {
	if n.config.SMTPHost == "" {
		return &NotifierError{
			Notifier: n.name,
			Message:  "SMTP host not configured",
		}
	}

	// Build email message
	to := notification.UserID // UserID is treated as email address
	if to == "" {
		return &NotifierError{
			Notifier: n.name,
			Message:  "recipient email address not provided",
		}
	}

	subject := notification.Title
	body, err := n.buildHTMLBody(notification)
	if err != nil {
		return &NotifierError{
			Notifier: n.name,
			Message:  "failed to build email body",
			Cause:    err,
		}
	}

	// Send email
	err = n.sendEmail(to, subject, body)
	if err != nil {
		n.logger.Error("failed to send email",
			"notification_id", notification.ID,
			"to", to,
			"error", err,
		)
		return &NotifierError{
			Notifier: n.name,
			Message:  "failed to send email",
			Cause:    err,
		}
	}

	n.logger.Info("email notification sent",
		"notification_id", notification.ID,
		"to", to,
		"subject", subject,
	)

	return nil
}

// buildHTMLBody creates an HTML email body from the notification.
func (n *EmailNotifier) buildHTMLBody(notification *Notification) (string, error) {
	// Use embedded template if no template dir specified
	tmpl := emailTemplate
	if n.config.TemplateDir != "" {
		// Load from file in production
		tmpl = emailTemplate
	}

	t, err := template.New("email").Parse(tmpl)
	if err != nil {
		return "", err
	}

	data := emailTemplateData{
		Title:       notification.Title,
		Body:        notification.Body,
		Priority:    string(notification.Priority),
		Timestamp:   time.Now().Format(time.RFC1123Z),
		Data:        notification.Data,
		LogoURL:     "https://spacemit.com/logo.png",
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}

	return buf.String(), nil
}

// sendEmail performs the actual SMTP delivery.
func (n *EmailNotifier) sendEmail(to, subject, htmlBody string) error {
	from := n.config.FromAddress
	if from == "" {
		from = n.config.Username
	}

	// Build email headers
	headers := make(map[string]string)
	headers["From"] = fmt.Sprintf("%s <%s>", n.config.FromName, from)
	headers["To"] = to
	headers["Subject"] = subject
	headers["MIME-Version"] = "1.0"
	headers["Content-Type"] = "text/html; charset=UTF-8"

	// Compose message
	var msg bytes.Buffer
	for k, v := range headers {
		msg.WriteString(fmt.Sprintf("%s: %s\r\n", k, v))
	}
	msg.WriteString("\r\n")
	msg.WriteString(htmlBody)

	// SMTP server address
	addr := fmt.Sprintf("%s:%d", n.config.SMTPHost, n.config.SMTPPort)

	// Authentication
	var auth smtp.Auth
	if n.config.Username != "" && n.config.Password != "" {
		auth = smtp.PlainAuth("", n.config.Username, n.config.Password, n.config.SMTPHost)
	}

	if n.config.UseTLS {
		return n.sendWithTLS(addr, auth, from, []string{to}, msg.Bytes())
	}

	return smtp.SendMail(addr, auth, from, []string{to}, msg.Bytes())
}

// sendWithTLS sends email using TLS encryption.
func (n *EmailNotifier) sendWithTLS(addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	tlsConfig := &tls.Config{
		ServerName: n.config.SMTPHost,
	}
	if n.config.SkipVerify {
		tlsConfig.InsecureSkipVerify = true
	}

	// Connect to SMTP server
	conn, err := tls.Dial("tcp", addr, tlsConfig)
	if err != nil {
		return fmt.Errorf("TLS dial: %w", err)
	}
	defer conn.Close()

	client, err := smtp.NewClient(conn, n.config.SMTPHost)
	if err != nil {
		return fmt.Errorf("SMTP client: %w", err)
	}
	defer client.Close()

	// Authenticate if credentials provided
	if auth != nil {
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("SMTP auth: %w", err)
		}
	}

	// Set sender and recipients
	if err := client.Mail(from); err != nil {
		return fmt.Errorf("SMTP mail from: %w", err)
	}
	for _, recipient := range to {
		if err := client.Rcpt(recipient); err != nil {
			return fmt.Errorf("SMTP rcpt to: %w", err)
		}
	}

	// Send message body
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP data: %w", err)
	}
	defer w.Close()

	_, err = w.Write(msg)
	if err != nil {
		return fmt.Errorf("SMTP write: %w", err)
	}

	return nil
}

// Available checks if email sending is properly configured.
func (n *EmailNotifier) Available() bool {
	return n.config.SMTPHost != "" && n.config.FromAddress != ""
}

// emailTemplateData holds data for the email template.
type emailTemplateData struct {
	Title     string
	Body      string
	Priority  string
	Timestamp string
	Data      map[string]interface{}
	LogoURL   string
}

// emailTemplate is the HTML template for email notifications.
const emailTemplate = `<!DOCTYPE html>
<html>
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>{{.Title}}</title>
    <style>
        body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; line-height: 1.6; color: #333; }
        .container { max-width: 600px; margin: 0 auto; padding: 20px; }
        .header { background: linear-gradient(135deg, #667eea 0%, #764ba2 100%); color: white; padding: 20px; border-radius: 8px 8px 0 0; }
        .content { background: #f8f9fa; padding: 20px; border-radius: 0 0 8px 8px; }
        .priority { display: inline-block; padding: 4px 12px; border-radius: 12px; font-size: 12px; font-weight: bold; }
        .priority-critical { background: #dc3545; color: white; }
        .priority-high { background: #fd7e14; color: white; }
        .priority-medium { background: #ffc107; color: #333; }
        .priority-low { background: #28a745; color: white; }
        .footer { margin-top: 20px; font-size: 12px; color: #666; }
        .data-table { width: 100%; margin-top: 15px; border-collapse: collapse; }
        .data-table th, .data-table td { padding: 8px; text-align: left; border-bottom: 1px solid #ddd; }
        .data-table th { background: #e9ecef; }
    </style>
</head>
<body>
    <div class="container">
        <div class="header">
            <h2 style="margin: 0;">{{.Title}}</h2>
            <span class="priority priority-{{.Priority}}">{{.Priority}}</span>
        </div>
        <div class="content">
            <p>{{.Body}}</p>
            {{if .Data}}
            <table class="data-table">
                {{range $k, $v := .Data}}
                <tr><th>{{$k}}</th><td>{{$v}}</td></tr>
                {{end}}
            </table>
            {{end}}
            <p style="margin-top: 20px; font-size: 12px; color: #666;">
                Sent: {{.Timestamp}}
            </p>
        </div>
        <div class="footer">
            <p>This is an automated message from VideoChat. Please do not reply to this email.</p>
        </div>
    </div>
</body>
</html>`
