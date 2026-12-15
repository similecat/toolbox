package notify

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SMTPConfig holds SMTP server credentials and sender settings.
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
}

// EmailAttachment represents an optional file attachment on an outbound email.
type EmailAttachment struct {
	Filename string
	MimeType string
	Path     string
}

// EmailMessage defines an outbound RFC-5322 multipart email.
type EmailMessage struct {
	To          string
	Subject     string
	TextBody    string
	HTMLBody    string
	Attachments []EmailAttachment
}

// ValidateHeaderValue rejects CRLF header injection attempts.
func ValidateHeaderValue(name, val string) error {
	if strings.ContainsAny(val, "\r\n") {
		return fmt.Errorf("email header injection rejected in %s", name)
	}
	return nil
}

// BuildMIMEMessage constructs an RFC-5322 multipart MIME message (text/plain + text/html + optional attachments).
func BuildMIMEMessage(from string, msg EmailMessage) ([]byte, error) {
	if err := ValidateHeaderValue("From", from); err != nil {
		return nil, err
	}
	if err := ValidateHeaderValue("To", msg.To); err != nil {
		return nil, err
	}
	if err := ValidateHeaderValue("Subject", msg.Subject); err != nil {
		return nil, err
	}

	bBytes := make([]byte, 8)
	_, _ = rand.Read(bBytes)
	mixedBoundary := "mc_mixed_" + hex.EncodeToString(bBytes)
	altBoundary := "mc_alt_" + hex.EncodeToString(bBytes)

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", from)
	fmt.Fprintf(&buf, "To: %s\r\n", msg.To)
	fmt.Fprintf(&buf, "Subject: %s\r\n", msg.Subject)
	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
	buf.WriteString("MIME-Version: 1.0\r\n")
	fmt.Fprintf(&buf, "Content-Type: multipart/mixed; boundary=%q\r\n\r\n", mixedBoundary)

	// Alternative part (text/plain + text/html)
	fmt.Fprintf(&buf, "--%s\r\n", mixedBoundary)
	fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", altBoundary)

	fmt.Fprintf(&buf, "--%s\r\n", altBoundary)
	buf.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
	buf.WriteString(msg.TextBody + "\r\n")

	if msg.HTMLBody != "" {
		fmt.Fprintf(&buf, "--%s\r\n", altBoundary)
		buf.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
		buf.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
		buf.WriteString(msg.HTMLBody + "\r\n")
	}
	fmt.Fprintf(&buf, "--%s--\r\n", altBoundary)

	// Attachments
	for _, att := range msg.Attachments {
		raw, err := os.ReadFile(att.Path)
		if err != nil {
			return nil, fmt.Errorf("read attachment %q: %w", att.Filename, err)
		}
		fname := filepath.Base(att.Filename)
		if err := ValidateHeaderValue("Attachment", fname); err != nil {
			return nil, err
		}
		mt := att.MimeType
		if mt == "" {
			mt = "application/octet-stream"
		}
		fmt.Fprintf(&buf, "--%s\r\n", mixedBoundary)
		fmt.Fprintf(&buf, "Content-Type: %s; name=%q\r\n", mt, fname)
		buf.WriteString("Content-Transfer-Encoding: base64\r\n")
		fmt.Fprintf(&buf, "Content-Disposition: attachment; filename=%q\r\n\r\n", fname)
		enc := base64.StdEncoding.EncodeToString(raw)
		for i := 0; i < len(enc); i += 76 {
			end := i + 76
			if end > len(enc) {
				end = len(enc)
			}
			buf.WriteString(enc[i:end] + "\r\n")
		}
	}

	fmt.Fprintf(&buf, "--%s--\r\n", mixedBoundary)
	return buf.Bytes(), nil
}

// SendSMTP delivers an email over SMTP, supporting implicit TLS (465), STARTTLS (587), and plain local/mock SMTP.
func SendSMTP(cfg SMTPConfig, msg EmailMessage) error {
	if strings.TrimSpace(cfg.Host) == "" {
		return errors.New("SMTP host is not configured; ask Mineclaw to set smtp.host, smtp.port, smtp.username, smtp.password, and smtp.from")
	}
	if strings.TrimSpace(msg.To) == "" {
		return errors.New("recipient user.email is not configured; ask Mineclaw to set your email (e.g. 'Set my email to alice@example.com')")
	}
	if cfg.Port <= 0 {
		cfg.Port = 587
	}
	from := strings.TrimSpace(cfg.From)
	if from == "" {
		from = cfg.Username
	}
	if from == "" {
		from = "mineclaw@localhost"
	}

	mimeBytes, err := BuildMIMEMessage(from, msg)
	if err != nil {
		return err
	}

	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	dialer := &net.Dialer{Timeout: 10 * time.Second}

	var client *smtp.Client
	if cfg.Port == 465 {
		conn, err := tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: cfg.Host})
		if err != nil {
			return fmt.Errorf("smtp tls dial %s: %w", addr, err)
		}
		client, err = smtp.NewClient(conn, cfg.Host)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp client init: %w", err)
		}
	} else {
		conn, err := dialer.Dial("tcp", addr)
		if err != nil {
			return fmt.Errorf("smtp dial %s: %w", addr, err)
		}
		client, err = smtp.NewClient(conn, cfg.Host)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp client init: %w", err)
		}
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: cfg.Host}); err != nil {
				_ = client.Close()
				return fmt.Errorf("smtp STARTTLS: %w", err)
			}
		}
	}
	defer client.Close()

	if cfg.Username != "" && cfg.Password != "" {
		if ok, _ := client.Extension("AUTH"); ok {
			auth := smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
			if err := client.Auth(auth); err != nil {
				return fmt.Errorf("smtp auth failed: %w", err)
			}
		}
	}
	if err := client.Mail(from); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	if err := client.Rcpt(msg.To); err != nil {
		return fmt.Errorf("smtp RCPT TO: %w", err)
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := wc.Write(mimeBytes); err != nil {
		_ = wc.Close()
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return client.Quit()
}
