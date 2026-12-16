package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"cascade/internal/protocol"
)

type arenaProbeConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c arenaProbeConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// arenaProbeTransport is a test-only experiment, not a deployed listener or
// an authorization protocol. Valid stock lengths cannot start with 0x16.
func arenaProbeTransport(ctx context.Context, conn net.Conn, config *tls.Config) (net.Conn, error) {
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return nil, err
	}
	unblock := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer unblock()
	r := bufio.NewReaderSize(conn, 32)
	buffered := arenaProbeConn{Conn: conn, reader: r}
	first, err := r.Peek(1)
	if err != nil {
		return nil, err
	}
	switch first[0] {
	case 0x16:
		encrypted := tls.Server(buffered, config)
		if err := encrypted.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		return encrypted, nil
	case 0, 1, 2, 3:
		header, err := r.Peek(8)
		if err != nil {
			return nil, err
		}
		// Match the existing frame limit and preregistration packet type.
		if binary.BigEndian.Uint32(header) <= 50*1024*1024 &&
			binary.BigEndian.Uint32(header[4:]) == protocol.TypePreregisterReceive {
			return buffered, nil
		}
	}
	return nil, errors.New("unrecognized game protocol")
}

func TestArenaTransportProbeSamePort(t *testing.T) {
	serverTLS, clientTLS := arenaProbeTLS(t)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	frame := arenaProbeFrame(t)

	// Leave stock preregistration incomplete while TLS handshakes and
	// exchanges game frames on a second connection accepted by this port.
	stock := arenaProbeDial(t, listener)
	raw := arenaProbeDial(t, listener)
	defer stock.Close()
	defer raw.Close()
	results := make(chan error, 2)
	for range 2 {
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer conn.Close()
			stream, err := arenaProbeTransport(t.Context(), conn, serverTLS)
			if err == nil {
				_, first, readErr := protocol.ReadPacketRaw(stream)
				switch {
				case readErr != nil:
					err = readErr
				case !bytes.Equal(first, frame):
					err = fmt.Errorf("first frame changed: %x", first)
				default:
					_, err = stream.Write(first)
				}
			}
			results <- err
		}()
	}
	if _, err := stock.Write(frame[:1]); err != nil {
		t.Fatal(err)
	}
	encrypted := tls.Client(arenaProbeFragmented{raw}, clientTLS)
	if err := encrypted.Handshake(); err != nil {
		t.Fatal(err)
	}
	arenaProbeEcho(t, encrypted, frame, frame)
	arenaProbeEcho(t, stock, frame[1:], frame)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

func TestArenaTransportProbeRejectsAndCancels(t *testing.T) {
	serverTLS, clientTLS := arenaProbeTLS(t)
	for _, tc := range []struct {
		name   string
		prefix []byte
		host   string
		cancel bool
		stall  bool
	}{
		{name: "unknown first byte", prefix: []byte{0xff}},
		{name: "invalid TLS hello", prefix: []byte{0x16, 3, 3, 0, 4, 0xff, 0, 0, 0}},
		{name: "wrong certificate hostname", host: "wrong.example.invalid"},
		{name: "read deadline during stock prefix", prefix: []byte{0}, stall: true},
		{name: "shutdown during stock prefix", prefix: []byte{0}, cancel: true},
		{name: "shutdown during TLS hello", prefix: []byte{0x16}, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			client := arenaProbeDial(t, listener)
			defer client.Close()
			server, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			result := make(chan error, 1)
			go func() {
				_, err := arenaProbeTransport(ctx, server, serverTLS)
				result <- err
			}()
			if tc.host != "" {
				cfg := clientTLS.Clone()
				cfg.ServerName = tc.host
				var verifyErr *tls.CertificateVerificationError
				if err := tls.Client(client, cfg).Handshake(); !errors.As(err, &verifyErr) {
					t.Fatalf("wanted certificate verification failure, got %v", err)
				}
			} else if _, err := client.Write(tc.prefix); err != nil {
				t.Fatal(err)
			}
			if tc.cancel {
				cancel()
			}
			select {
			case err := <-result:
				if err == nil {
					t.Fatal("unexpected protocol acceptance")
				}
				var timeout net.Error
				if timedOut := errors.As(err, &timeout) && timeout.Timeout(); timedOut != tc.stall {
					t.Fatalf("unexpected deadline result (wanted timeout %t): %v", tc.stall, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("negotiation did not stop")
			}
		})
	}
}

func TestArenaTransportProbeBundledJVM(t *testing.T) {
	game := os.Getenv("RW_GAME_DIR")
	if game == "" {
		t.Skip("set RW_GAME_DIR to exercise the installed Linux game's JVM")
	}
	work := t.TempDir()
	javac := exec.CommandContext(t.Context(), "javac", "--release", "8", "-Xlint:-options",
		"-d", work, "testdata/ArenaTlsProbe.java")
	if out, err := javac.CombinedOutput(); err != nil {
		t.Fatalf("compile JVM probe: %v\n%s", err, out)
	}
	serverTLS, root := arenaProbeTLSChain(t)
	// Force TLS 1.2 to match the shipped Java 8u131 client.
	serverTLS.MaxVersion = tls.VersionTLS12
	path := filepath.Join(work, "root.der")
	if err := os.WriteFile(path, root, 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
	for _, tc := range []struct {
		name, host, trust string
		accept, omitChain bool
	}{
		{name: "complete-chain", host: "lobby.example.invalid", trust: path, accept: true},
		{name: "wrong-hostname", host: "other.example.invalid", trust: path},
		{name: "missing-intermediate", host: "lobby.example.invalid", trust: path, omitChain: true},
		{name: "unchanged-JVM-trust-store", host: "lobby.example.invalid", trust: "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := serverTLS.Clone()
			if tc.omitChain {
				leaf := serverTLS.Certificates[0]
				leaf.Certificate = leaf.Certificate[:1]
				cfg.Certificates = []tls.Certificate{leaf}
			}
			result := make(chan error, 1)
			if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			go func() {
				conn, err := listener.Accept()
				if err == nil {
					defer conn.Close()
					_, err = arenaProbeTransport(t.Context(), conn, cfg)
				}
				result <- err
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			outcome := "reject"
			if tc.accept {
				outcome = "accept"
			}
			java := exec.CommandContext(ctx, filepath.Join(game, "jvm-linux", "bin", "java"),
				"-cp", work, "ArenaTlsProbe", "127.0.0.1", port, tc.host, tc.trust, outcome)
			out, javaErr := java.CombinedOutput()
			serverErr := <-result
			if javaErr != nil || (serverErr == nil) != tc.accept {
				t.Fatalf("JVM: %v\n%s\nserver: %v", javaErr, out, serverErr)
			}
		})
	}
}

func arenaProbeTLSChain(t *testing.T) (*tls.Config, []byte) {
	t.Helper()
	issue := func(serial int64, name string, ca bool, parent *x509.Certificate, signer *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		cert := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			Subject:               pkix.Name{CommonName: name},
			NotBefore:             now.Add(-time.Minute),
			NotAfter:              now.Add(time.Hour),
			BasicConstraintsValid: true,
			IsCA:                  ca,
			KeyUsage:              x509.KeyUsageDigitalSignature,
		}
		if ca {
			cert.KeyUsage |= x509.KeyUsageCertSign
		} else {
			cert.DNSNames = []string{name}
			cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}
		if parent == nil {
			parent, signer = cert, key
		}
		der, err := x509.CreateCertificate(rand.Reader, cert, parent, &key.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return parsed, key
	}
	root, rootKey := issue(1, "Arena Test Root", true, nil, nil)
	intermediate, intermediateKey := issue(2, "Arena Test Intermediate", true, root, rootKey)
	leaf, leafKey := issue(3, "lobby.example.invalid", false, intermediate, intermediateKey)
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw, intermediate.Raw}, PrivateKey: leafKey}},
	}, root.Raw
}

type arenaProbeFragmented struct{ net.Conn }

func (c arenaProbeFragmented) Write(p []byte) (int, error) {
	if len(p) < 2 {
		return c.Conn.Write(p)
	}
	n, err := c.Conn.Write(p[:1])
	if err != nil {
		return n, err
	}
	m, err := c.Conn.Write(p[1:])
	return n + m, err
}

func arenaProbeDial(t *testing.T, listener net.Listener) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	return conn
}

func arenaProbeFrame(t *testing.T) []byte {
	t.Helper()
	w := protocol.NewWriter()
	w.String("com.corrodinggames.rts")
	w.Int32(1)
	w.Int32(176)
	var buf bytes.Buffer
	if err := protocol.WritePacket(&buf, protocol.Packet{
		Type: protocol.TypePreregisterReceive,
		Body: w.Bytes(),
	}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func arenaProbeEcho(t *testing.T, conn net.Conn, send, want []byte) {
	t.Helper()
	if _, err := conn.Write(send); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("echo got %x, want %x, error %v", got, want, err)
	}
}

func arenaProbeTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "Arena Loopback Test"},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Minute),
		DNSNames:     []string{"lobby.example.invalid"},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	trustedLeaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(trustedLeaf)
	return &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		}, &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    roots,
			ServerName: cert.DNSNames[0],
		}
}
