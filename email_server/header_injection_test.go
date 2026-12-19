package email_server

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

// A Subject decoded from a received mail (=?utf-8?q?x=0D=0A...?=) can hold
// CR/LF. Copied into an auto-reply, it must not add headers or a body.
func TestGeneratedHeadersStayOnOneLine(t *testing.T) {
	c := &SMTPClient{}
	raw, err := c.buildMIMEMessage(&EmailMessage{
		From:      "postmaster@example.com",
		To:        []string{"victim@example.org"},
		Subject:   "Re: hi\r\nBcc: someone@evil.test\r\n\r\nInjected body",
		BodyPlain: "auto reply",
	})
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	for _, line := range strings.Split(string(head), "\r\n") {
		if strings.HasPrefix(line, "Bcc:") {
			t.Fatalf("injected header line: %q", line)
		}
	}
	if bytes.Contains(raw, []byte("\r\n\r\nInjected body")) {
		t.Fatal("injected body")
	}
}

// A POP3 client sending a line with no end must be cut off, not buffered.
func TestPOP3LineIsBounded(t *testing.T) {
	r := bufio.NewReader(strings.NewReader(strings.Repeat("A", 1<<20)))
	if _, err := readPOP3Line(r); err != errPOP3LineTooLong {
		t.Fatalf("err = %v, want errPOP3LineTooLong", err)
	}
	r = bufio.NewReader(strings.NewReader("USER alice\r\nPASS x\r\n"))
	if line, err := readPOP3Line(r); err != nil || line != "USER alice\r\n" {
		t.Fatalf("line = %q, %v", line, err)
	}
}
