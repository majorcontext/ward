package gcp

import (
	"bufio"
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

// The proxy itself runs. Only the name server and the way to the internet are replaced, and each connection that it opens
// reaches the test server.
const egressProgram = `
import socket, sys
sys.path.insert(0, "tofu/files/runner")
import egress
mode, upstream, names = sys.argv[1], sys.argv[2], dict(a.split("=") for a in sys.argv[3:])
if mode:
    egress.IDLE = 0.01
if mode == "wait":
    egress.Activity.idle = lambda self: print("waited", flush=True)
def lookup(host, port, *_):
    if host not in names:
        raise socket.gaierror("unknown name")
    return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", (a, port)) for a in names[host].split(",")]
def connect(address, timeout):
    if address != ("8.8.8.8", 443):
        raise OSError(f"the proxy connects to {address}")
    host, port = upstream.split(":")
    s = socket.socket()
    s.settimeout(timeout)
    s.connect((host, int(port)))
    return s
egress.socket.getaddrinfo, egress.socket.create_connection = lookup, connect
with egress.Proxy(("127.0.0.1", 0), names) as proxy:
    print(proxy.server_address[1], flush=True)
    proxy.serve_forever()
`

// egressProxy starts the proxy. With the mode "wait" no connection is idle, and waited gets a value each time that the proxy
// finds nothing to read for its limit. With "short" the limit is real, but short.
func egressProxy(t *testing.T, mode string, waited chan<- struct{}, handler http.HandlerFunc) (address string, connections *atomic.Int32) {
	t.Helper()
	need(t, "python3")
	connections = new(atomic.Int32)
	upstream := httptest.NewUnstartedServer(handler)
	upstream.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			connections.Add(1)
		}
	}
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	cmd := exec.Command("python3", "-u", "-B", "-c", egressProgram, mode, upstream.Listener.Addr().String(),
		"proxy.example.com=8.8.8.8", "inside.example.com=10.20.0.2", "metadata.example.com=169.254.169.254",
		"host.example.com=127.0.0.1", "mixed.example.com=8.8.8.8,192.168.254.1", "group.example.com=224.0.0.1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lines := bufio.NewReader(out)
	port, err := lines.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			line, err := lines.ReadString('\n')
			if err != nil {
				return
			}
			if line == "waited\n" {
				select {
				case waited <- struct{}{}:
				default:
				}
			}
		}
	}()
	return "127.0.0.1:" + strings.TrimSpace(port), connections
}

func echo(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) }

func through(t *testing.T, address string) *http.Client {
	transport := &http.Transport{
		Proxy:           http.ProxyURL(&url.URL{Scheme: "http", Host: address}),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func TestEgressKeepsAConnectionThatMovesBytesInOneDirection(t *testing.T) {
	t.Parallel()
	waited := make(chan struct{})
	address, _ := egressProxy(t, "wait", waited, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first ")
		_ = http.NewResponseController(w).Flush()
		// Both directions run into their limit more than once before the rest comes.
		for range 6 {
			select {
			case <-waited:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, "last")
	})
	resp, err := through(t, address).Get("https://proxy.example.com/x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, err := io.ReadAll(resp.Body); err != nil || string(got) != "first last" {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestEgressEndsAnIdleConnection(t *testing.T) {
	t.Parallel()
	address, _ := egressProxy(t, "short", nil, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	if resp, err := through(t, address).Get("https://proxy.example.com/x"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("%s, want an error", resp.Status)
	}
}

func TestEgressPassesTLSToAListedHost(t *testing.T) {
	t.Parallel()
	address, _ := egressProxy(t, "", nil, echo)
	body := bytes.Repeat([]byte("0123456789abcdef"), 1<<17)
	resp, err := through(t, address).Post("https://proxy.example.com/x", "text/plain", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, err := io.ReadAll(resp.Body); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("%d of %d bytes came back, %v", len(got), len(body), err)
	}
}

func TestEgressRefusesEverythingElse(t *testing.T) {
	t.Parallel()
	address, connections := egressProxy(t, "", nil, echo)
	connect := func(target string) string {
		return fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %[1]s\r\n\r\n", target)
	}
	for name, c := range map[string]struct{ request, reason string }{
		"another host":                       {connect("other.example.com:443"), "not in the list"},
		"a host below a listed one":          {connect("a.proxy.example.com:443"), "not in the list"},
		"a host that begins like a listed":   {connect("proxy.example.com.example.net:443"), "not in the list"},
		"a final dot":                        {connect("proxy.example.com.:443"), "not in the list"},
		"capital letters":                    {connect("PROXY.example.com:443"), "not in the list"},
		"an address":                         {connect("8.8.8.8:443"), "not in the list"},
		"an IPv6 address":                    {connect("[2001:4860:4860::8888]:443"), "only CONNECT passes"},
		"the metadata server":                {connect("169.254.169.254:443"), "not in the list"},
		"the name of the metadata server":    {connect("metadata.google.internal:443"), "not in the list"},
		"the IPv6 address of metadata":       {connect("[fd20:ce::254]:443"), "only CONNECT passes"},
		"a listed host on port 80":           {connect("proxy.example.com:80"), "is not 443"},
		"a listed host on port 8443":         {connect("proxy.example.com:8443"), "is not 443"},
		"a listed host without TLS":          {"GET http://proxy.example.com/ HTTP/1.1\r\nHost: proxy.example.com\r\n\r\n", "only CONNECT passes"},
		"a listed name of the VPC":           {connect("inside.example.com:443"), "not public"},
		"a listed name of metadata":          {connect("metadata.example.com:443"), "not public"},
		"a listed name of the host":          {connect("host.example.com:443"), "not public"},
		"a public and a private address":     {connect("mixed.example.com:443"), "not public"},
		"a listed name of a multicast group": {connect("group.example.com:443"), "not public"},
	} {
		t.Run(name, func(t *testing.T) {
			conn := dial(t, address)
			if _, err := io.WriteString(conn, c.request); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), c.reason) {
				t.Errorf("%d %q, want 403 with %q", resp.StatusCode, body, c.reason)
			}
		})
	}
	for name, open := range map[string]func(net.Conn) error{
		"another TLS name": func(c net.Conn) error {
			return tls.Client(c, &tls.Config{ServerName: "storage.example.net", InsecureSkipVerify: true}).Handshake()
		},
		"a hidden TLS name": func(c net.Conn) error {
			return tls.Client(c, &tls.Config{ServerName: "hidden.example.net", MinVersion: tls.VersionTLS13, EncryptedClientHelloConfigList: echConfigs(t, "proxy.example.com"), InsecureSkipVerify: true}).Handshake()
		},
		"no TLS name": func(c net.Conn) error {
			return tls.Client(c, &tls.Config{InsecureSkipVerify: true}).Handshake()
		},
		"no TLS": func(c net.Conn) error {
			if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: proxy.example.com\r\n\r\n"); err != nil {
				return err
			}
			_, err := c.Read(make([]byte, 1))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := dial(t, address)
			if _, err := io.WriteString(conn, connect("proxy.example.com:443")); err != nil {
				t.Fatal(err)
			}
			if resp, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("%v %v, want 200", resp, err)
			}
			if err := open(conn); err == nil {
				t.Error("the connection passes")
			}
		})
	}
	if n := connections.Load(); n != 0 {
		t.Errorf("the proxy opened %d connections, want none", n)
	}
}

func dial(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// echConfigs returns a list with one configuration, so that a client shows the name public and encrypts the real one.
func echConfigs(t *testing.T, public string) []byte {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	vector := func(data []byte) []byte {
		return append(binary.BigEndian.AppendUint16(nil, uint16(len(data))), data...)
	}
	const x25519, sha256, aes128 = 0x0020, 0x0001, 0x0001
	contents := []byte{1}
	contents = binary.BigEndian.AppendUint16(contents, x25519)
	contents = append(contents, vector(key.PublicKey().Bytes())...)
	contents = append(contents, vector([]byte{0, sha256, 0, aes128})...)
	contents = append(contents, 32, byte(len(public)))
	contents = append(contents, public...)
	contents = append(contents, 0, 0)
	return vector(append([]byte{0xfe, 0x0d}, vector(contents)...))
}
