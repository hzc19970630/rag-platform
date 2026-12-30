// Command gmprobe verifies a live GM/T 0024 (TLCP 1.1 / NTLS) dual-certificate
// TLS gateway by performing a strict SM2 certificate-chain handshake and an
// HTTP GET request (default /healthz) over the negotiated SM2/SM4/SM3 tunnel.
// Kept in its own scripts/gmprobe module so the application binary stays free
// of any embedded GM TLS stack (MILESTONES.md B31 boundary).
package main

import (
	"bufio"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"gitee.com/Trisia/gotlcp/tlcp"
	"github.com/emmansun/gmsm/smx509"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8443", "GM/T 0024 TLS target host:port")
	serverName := flag.String("server-name", "localhost", "SNI / certificate hostname to verify")
	caFile := flag.String("ca", "", "Path to SM2 CA PEM file")
	path := flag.String("path", "/healthz", "HTTP path to request over TLCP")
	flag.Parse()

	if strings.TrimSpace(*caFile) == "" {
		fmt.Fprintln(os.Stderr, "FAIL: -ca is required")
		os.Exit(1)
	}
	caPEM, err := os.ReadFile(*caFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: read CA file %s: %v\n", *caFile, err)
		os.Exit(1)
	}
	roots := smx509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		fmt.Fprintf(os.Stderr, "FAIL: failed to parse SM2 CA PEM from %s\n", *caFile)
		os.Exit(1)
	}

	cfg := &tlcp.Config{
		RootCAs:    roots,
		ServerName: *serverName,
		MinVersion: tlcp.VersionTLCP,
		MaxVersion: tlcp.VersionTLCP,
		CipherSuites: []uint16{
			tlcp.TLCP_ECC_SM4_GCM_SM3,
			tlcp.TLCP_ECDHE_SM4_GCM_SM3,
			tlcp.TLCP_ECC_SM4_CBC_SM3,
			tlcp.TLCP_ECDHE_SM4_CBC_SM3,
		},
	}

	conn, err := tlcp.Dial("tcp", *addr, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: GM/T 0024 TLCP handshake to %s failed: %v\n", *addr, err)
		os.Exit(1)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	state := conn.ConnectionState()
	if state.Version != tlcp.VersionTLCP {
		fmt.Fprintf(os.Stderr, "FAIL: unexpected protocol version 0x%04x (want TLCP 0x0101)\n", state.Version)
		os.Exit(1)
	}
	cipherName := tlcp.CipherSuiteName(state.CipherSuite)
	if !strings.Contains(cipherName, "SM4") || !strings.Contains(cipherName, "SM3") {
		fmt.Fprintf(os.Stderr, "FAIL: unexpected non-GM cipher suite %q\n", cipherName)
		os.Exit(1)
	}
	if len(state.PeerCertificates) < 2 {
		fmt.Fprintf(os.Stderr, "FAIL: expected GM/T 0024 dual certificates (sign + enc), got %d\n", len(state.PeerCertificates))
		os.Exit(1)
	}

	reqLine := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", *path, *serverName)
	if _, err := conn.Write([]byte(reqLine)); err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: write HTTP request over TLCP: %v\n", err)
		os.Exit(1)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: read HTTP response over TLCP: %v\n", err)
		os.Exit(1)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "FAIL: GET %s over GM/T 0024 returned HTTP %d (want 200)\n", *path, resp.StatusCode)
		os.Exit(1)
	}

	fmt.Printf(
		"PASS: GM/T 0024 TLCPv1.1 handshake verified (cipher=%s, dualCerts=%d, signCN=%s, encCN=%s, GET %s=%d)\n",
		cipherName,
		len(state.PeerCertificates),
		state.PeerCertificates[0].Subject.CommonName,
		state.PeerCertificates[1].Subject.CommonName,
		*path,
		resp.StatusCode,
	)
}
