package authn

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

// Mailer sends a short plain-text email. It is a port: the PSP names no
// provider. SMTP reaches nearly all of them; LogMailer is for development.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
}

// LogMailer writes the email to the log instead of sending it. Development
// only: it prints reset and verification links.
type LogMailer struct{ Log *slog.Logger }

func (m LogMailer) Send(_ context.Context, to, subject, body string) error {
	m.Log.Info("email (not sent: development mailer)", "to", to, "subject", subject, "body", body)
	return nil
}

// SMTPMailer sends through any SMTP provider. It insists on TLS (STARTTLS on
// 587, or implicit TLS on 465) unless Insecure is set for a local test server.
type SMTPMailer struct {
	Host, User, Password, From string
	Port                       int
	Insecure                   bool
	Timeout                    time.Duration
}

// NewSMTPMailer checks the settings.
func NewSMTPMailer(host string, port int, user, password, from string, insecure bool) (*SMTPMailer, error) {
	if host == "" || port <= 0 {
		return nil, errors.New("authn: SMTP needs a host and port")
	}
	if a, err := mail.ParseAddress(from); err != nil || a.Address == "" {
		return nil, errors.New("authn: MAIL_FROM must be an email address")
	}
	return &SMTPMailer{Host: host, Port: port, User: user, Password: password, From: from, Insecure: insecure, Timeout: 10 * time.Second}, nil
}

func (m *SMTPMailer) Send(ctx context.Context, to, subject, body string) error {
	if strings.ContainsAny(to+subject, "\r\n") {
		return errors.New("authn: header injection refused")
	}
	from, _ := mail.ParseAddress(m.From)
	msg := "From: " + m.From + "\r\nTo: " + to + "\r\nSubject: " + subject +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nDate: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n\r\n" +
		strings.ReplaceAll(body, "\n", "\r\n") + "\r\n"
	addr := net.JoinHostPort(m.Host, fmt.Sprint(m.Port))
	d := net.Dialer{Timeout: m.Timeout}
	var conn net.Conn
	var err error
	if m.Port == 465 && !m.Insecure {
		conn, err = tls.DialWithDialer(&d, "tcp", addr, &tls.Config{ServerName: m.Host, MinVersion: tls.VersionTLS12})
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("authn: reaching the mail server: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	} else {
		conn.SetDeadline(time.Now().Add(m.Timeout))
	}
	c, err := smtp.NewClient(conn, m.Host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if m.Port != 465 && !m.Insecure {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("authn: the mail server does not offer STARTTLS")
		}
		if err := c.StartTLS(&tls.Config{ServerName: m.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if m.User != "" {
		if err := c.Auth(smtp.PlainAuth("", m.User, m.Password, m.Host)); err != nil {
			return fmt.Errorf("authn: mail server sign-in: %w", err)
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
