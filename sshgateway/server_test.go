package sshgateway

import (
	"bufio"
	"net"
	"strings"
	"testing"
)

func TestReadHTTPConnectTarget(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantHost  string
		wantPort  int
		wantError bool
	}{
		{
			name:     "valid connect with port 22",
			raw:      "CONNECT test01.sshd.navfirst.com:22 HTTP/1.1\r\nHost: test01.sshd.navfirst.com:22\r\nUser-Agent: nc\r\n\r\n",
			wantHost: "test01.sshd.navfirst.com",
			wantPort: 22,
		},
		{
			name:     "valid connect without explicit port defaults to 22",
			raw:      "CONNECT test01 HTTP/1.0\r\n\r\n",
			wantHost: "test01",
			wantPort: 22,
		},
		{
			name:     "trailing dot stripped",
			raw:      "CONNECT test01.sshd.navfirst.com.:22 HTTP/1.1\r\n\r\n",
			wantHost: "test01.sshd.navfirst.com",
			wantPort: 22,
		},
		{
			name:      "rejects non-22 port",
			raw:       "CONNECT example.com:443 HTTP/1.1\r\n\r\n",
			wantError: true,
		},
		{
			name:      "rejects non-CONNECT method",
			raw:       "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n",
			wantError: true,
		},
		{
			name:      "rejects invalid HTTP version",
			raw:       "CONNECT test01:22 SSH/2.0\r\n\r\n",
			wantError: true,
		},
		{
			name:      "rejects oversized request line",
			raw:       "CONNECT " + strings.Repeat("a", 1100) + ":22 HTTP/1.1\r\n\r\n",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, port, err := readHTTPConnectTarget(bufio.NewReader(strings.NewReader(tt.raw)))
			if tt.wantError {
				if err == nil {
					t.Fatalf("expected error, got host=%q port=%d", host, port)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if host != tt.wantHost || port != tt.wantPort {
				t.Fatalf("got (%q, %d), want (%q, %d)", host, port, tt.wantHost, tt.wantPort)
			}
		})
	}
}

func TestParseConnectAuthority(t *testing.T) {
	host, port, err := parseConnectAuthority("[2001:db8::1]:22")
	if err != nil || host != "2001:db8::1" || port != 22 {
		t.Fatalf("ipv6 authority = (%q, %d, %v)", host, port, err)
	}
	if _, _, err := parseConnectAuthority(""); err == nil {
		t.Fatalf("expected error on empty authority")
	}
	if _, _, err := parseConnectAuthority("host:70000"); err == nil {
		t.Fatalf("expected error on out-of-range port")
	}
}

func TestWriteConnectError(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	go func() {
		writeConnectError(server, 403, "Forbidden")
		_ = server.Close()
	}()

	reader := bufio.NewReader(client)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	if line != "HTTP/1.1 403 Forbidden\r\n" {
		t.Fatalf("status line = %q, want HTTP/1.1 403 Forbidden\\r\\n", line)
	}
}
