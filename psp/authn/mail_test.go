package authn

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
)

// fakeSMTP accepts one message in clear text and hands back what it received.
func fakeSMTP(t *testing.T) (port int, got chan string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r, w := bufio.NewReader(c), bufio.NewWriter(c)
		say := func(s string) { w.WriteString(s + "\r\n"); w.Flush() }
		say("220 fake")
		var data strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
				say("250 fake")
			case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
				data.WriteString(line)
				say("250 ok")
			case cmd == "DATA":
				say("354 go")
				for {
					l, _ := r.ReadString('\n')
					if l == ".\r\n" {
						break
					}
					data.WriteString(l)
				}
				say("250 queued")
			case cmd == "QUIT":
				say("221 bye")
				got <- data.String()
				return
			default:
				say("502 no")
			}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, got
}

func TestSMTPMailerSendsAPlainTextMessage(t *testing.T) {
	port, got := fakeSMTP(t)
	m, err := NewSMTPMailer("127.0.0.1", port, "", "", "OpenUPI <no-reply@shop.example>", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Send(context.Background(), "a@x.io", "Reset your password", "Open this link:\nhttps://x/login#reset=t"); err != nil {
		t.Fatal(err)
	}
	msg := <-got
	for _, want := range []string{"MAIL FROM:<no-reply@shop.example>", "RCPT TO:<a@x.io>", "Subject: Reset your password", "Content-Type: text/plain; charset=utf-8", "https://x/login#reset=t"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in\n%s", want, msg)
		}
	}
}

func TestSMTPMailerRefusesHeaderInjectionAndClearText(t *testing.T) {
	m, _ := NewSMTPMailer("127.0.0.1", 1, "", "", "no-reply@shop.example", true)
	if err := m.Send(context.Background(), "a@x.io\r\nBcc: evil@x.io", "s", "b"); err == nil {
		t.Fatal("a header was injected through the address")
	}
	port, _ := fakeSMTP(t)
	strict, _ := NewSMTPMailer("127.0.0.1", port, "", "", "no-reply@shop.example", false)
	if err := strict.Send(context.Background(), "a@x.io", "s", "b"); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("sent without TLS: %v", err)
	}
	if _, err := NewSMTPMailer("", 587, "", "", "x@y.z", false); err == nil {
		t.Fatal("no host accepted")
	}
	if _, err := NewSMTPMailer("h", 587, "", "", "not an address", false); err == nil {
		t.Fatal("bad from accepted")
	}
}
