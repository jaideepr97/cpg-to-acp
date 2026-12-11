// Copyright 2026. Licensed under the Apache License, Version 2.0.

package gatewayauth

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	openshellv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func testPKI(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	script, err := filepath.Abs("../../scripts/lib/openshell-pki.sh")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("bash", "-c", `source "$1"; openshell_generate_pki "$2" localhost`, "pki", script, directory)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("test PKI failed: %v %s", err, output)
	}
	return directory
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func testCertPool(t *testing.T, path string) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(readTestFile(t, path)) {
		t.Fatal("invalid test CA")
	}
	return pool
}

func mtlsConfig(directory, endpoint string) Config {
	return Config{Mode: ModeMTLS, Endpoint: endpoint, CertificateFile: filepath.Join(directory, "controller.crt"), KeyFile: filepath.Join(directory, "controller.key"), CAFile: filepath.Join(directory, "server-ca.crt")}
}

func newMTLSTestServer(t *testing.T, directory string) (string, *atomic.Int32, func(string)) {
	t.Helper()
	config := func(directory string) *tls.Config {
		pair, err := tls.LoadX509KeyPair(filepath.Join(directory, "server.crt"), filepath.Join(directory, "server.key"))
		if err != nil {
			t.Fatal(err)
		}
		return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}, ClientCAs: testCertPool(t, filepath.Join(directory, "client-ca.crt")), ClientAuth: tls.VerifyClientCertIfGiven, NextProtos: []string{"h2"}}
	}
	var active atomic.Pointer[tls.Config]
	active.Store(config(directory))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var creates atomic.Int32
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return active.Load(), nil }})), grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		remote, ok := peer.FromContext(ctx)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "missing client identity")
		}
		info, ok := remote.AuthInfo.(credentials.TLSInfo)
		if !ok || len(info.State.VerifiedChains) == 0 {
			return nil, status.Error(codes.Unauthenticated, "missing verified client identity")
		}
		creates.Add(1)
		return handler(ctx, req)
	}))
	pb.RegisterOpenShellServer(server, &fixtureGateway{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return "https://" + listener.Addr().String(), &creates, func(directory string) { active.Store(config(directory)) }
}

func createWithConfig(t *testing.T, connection *Connection) error {
	t.Helper()
	config, err := connection.ClientConfig("", false)
	if err != nil {
		return err
	}
	sdk, err := openshellv1.NewClient(config)
	if err != nil {
		return err
	}
	defer func() { _ = sdk.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = sdk.Sandboxes().Create(ctx, "default", "mtls-test", &openshellv1.SandboxSpec{})
	return err
}

func TestGatewayMTLSConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Config)
	}{
		{"plaintext", func(c *Config) { c.Endpoint = "http://gateway.test" }},
		{"missing certificate", func(c *Config) { c.CertificateFile = "" }},
		{"missing key", func(c *Config) { c.KeyFile = "" }},
		{"contradictory OIDC", func(c *Config) { c.ClientID = "unexpected" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := mtlsConfig("/missing", "https://gateway.test")
			tt.change(&config)
			if _, err := New(config); !errors.Is(err, ErrConfiguration) {
				t.Fatalf("expected configuration refusal, got %v", err)
			}
		})
	}
	connection, err := New(mtlsConfig("/sensitive/missing", "https://gateway.test"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.ClientConfig("https://attacker.test", false); !errors.Is(err, ErrConfiguration) {
		t.Fatal("untrusted endpoint was accepted")
	}
	if _, err := connection.ClientConfig("", true); !errors.Is(err, ErrConfiguration) {
		t.Fatal("TLS bypass was accepted")
	}
	if _, err := connection.ClientConfig("", false); !errors.Is(err, ErrTLS) || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("unsafe missing credential error: %v", err)
	}
}

func TestGatewayMTLSRefusalAndIssuerReplacement(t *testing.T) {
	first := testPKI(t)
	second := testPKI(t)
	endpoint, creates, rotateServer := newMTLSTestServer(t, first)
	stable := t.TempDir()
	generation := filepath.Join(stable, "generation")
	if err := os.Symlink(first, generation); err != nil {
		t.Fatal(err)
	}
	connection, err := New(mtlsConfig(generation, endpoint))
	if err != nil {
		t.Fatal(err)
	}
	if err := createWithConfig(t, connection); err != nil {
		t.Fatal(err)
	}
	anonymousConfig := Config{Endpoint: endpoint, Mode: ModeNone, DevInsecure: true, CAFile: filepath.Join(first, "server-ca.crt")}
	anonymous, err := New(anonymousConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := createWithConfig(t, anonymous); !openshellv1.IsUnauthenticated(err) {
		t.Fatalf("expected explicit API authentication refusal, got %v", err)
	}
	// Merely having another certificate (even a valid server certificate signed
	// by the gateway's server CA) does not confer management-client identity.
	untrusted := mtlsConfig(second, endpoint)
	untrusted.CAFile = filepath.Join(first, "server-ca.crt")
	other, err := New(untrusted)
	if err != nil {
		t.Fatal(err)
	}
	if err := createWithConfig(t, other); err == nil {
		t.Fatal("untrusted management issuer accepted")
	}
	serverAsClient := mtlsConfig(first, endpoint)
	serverAsClient.CertificateFile = filepath.Join(first, "server.crt")
	serverAsClient.KeyFile = filepath.Join(first, "server.key")
	wrongPurpose, err := New(serverAsClient)
	if err != nil {
		t.Fatal(err)
	}
	if err := createWithConfig(t, wrongPurpose); err == nil {
		t.Fatal("server identity was accepted as management client")
	}
	if creates.Load() != 1 {
		t.Fatal("unauthorized requests reached handler")
	}
	// Both issuing CAs and the leaves change, while this exact Connection and
	// controller configuration remain alive. Only projected files/trust change.
	rotateServer(second)
	if err := os.Symlink(second, filepath.Join(stable, "next")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(stable, "next"), generation); err != nil {
		t.Fatal(err)
	}
	if err := createWithConfig(t, connection); err != nil {
		t.Fatalf("issuer replacement required rebuilding controller logic: %v", err)
	}
	if creates.Load() != 2 {
		t.Fatal("renewed client did not reach handler")
	}
	// A bad/mismatched renewal must fail closed rather than retaining an old key.
	writeTestFile(t, filepath.Join(second, "controller.key"), readTestFile(t, filepath.Join(first, "controller.key")))
	if err := createWithConfig(t, connection); !errors.Is(err, ErrTLS) {
		t.Fatalf("mismatched key was not refused locally: %v", err)
	}
}

func resignTestCertificate(t *testing.T, directory, identity, authority string, change func(*x509.Certificate)) {
	t.Helper()
	block, _ := pem.Decode(readTestFile(t, filepath.Join(directory, identity+".crt")))
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	block, _ = pem.Decode(readTestFile(t, filepath.Join(directory, authority+"-ca.crt")))
	issuer, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	block, _ = pem.Decode(readTestFile(t, filepath.Join(directory, authority+"-ca.key")))
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	change(leaf)
	encoded, err := x509.CreateCertificate(rand.Reader, leaf, issuer, leaf.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(directory, identity+".crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: encoded}))
}

func TestGatewayMTLSExpiredAndWrongHostname(t *testing.T) {
	for _, test := range []struct {
		name, identity, authority string
		change                    func(*x509.Certificate)
	}{
		{"expired client", "controller", "client", func(cert *x509.Certificate) {
			cert.NotBefore = time.Now().Add(-2 * time.Hour)
			cert.NotAfter = time.Now().Add(-time.Hour)
		}},
		{"wrong server hostname", "server", "server", func(cert *x509.Certificate) { cert.DNSNames = []string{"wrong.example.test"}; cert.IPAddresses = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := testPKI(t)
			resignTestCertificate(t, directory, test.identity, test.authority, test.change)
			endpoint, creates, _ := newMTLSTestServer(t, directory)
			connection, err := New(mtlsConfig(directory, endpoint))
			if err != nil {
				t.Fatal(err)
			}
			if err := createWithConfig(t, connection); err == nil {
				t.Fatal("invalid peer certificate was accepted")
			}
			if creates.Load() != 0 {
				t.Fatal("invalid TLS request reached management handler")
			}
		})
	}
}

func TestGatewayMTLSDefaultEnvironment(t *testing.T) {
	for _, name := range []string{"OPENSHELL_GATEWAY_ENDPOINT", "OPENSHELL_OIDC_ISSUER", "OPENSHELL_OIDC_CLIENT_ID", "OPENSHELL_OIDC_AUDIENCE", "OPENSHELL_OIDC_CLIENT_SECRET_FILE", "OPENSHELL_GATEWAY_CA_FILE", "OPENSHELL_OIDC_SCOPES", "OPENSHELL_AUTH_MODE", "OPENSHELL_DEV_INSECURE", "OPENSHELL_GATEWAY_INSECURE", "OPENSHELL_MTLS_CERT_FILE", "OPENSHELL_MTLS_KEY_FILE"} {
		t.Setenv(name, "")
	}
	directory := testPKI(t)
	t.Setenv("OPENSHELL_GATEWAY_ENDPOINT", "https://gateway.test")
	t.Setenv("OPENSHELL_MTLS_CERT_FILE", filepath.Join(directory, "controller.crt"))
	t.Setenv("OPENSHELL_MTLS_KEY_FILE", filepath.Join(directory, "controller.key"))
	connection, err := FromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if connection.config.Mode != ModeMTLS {
		t.Fatal("default mode is not mTLS")
	}
	if _, err := connection.ClientConfig("", false); err != nil {
		t.Fatal(err)
	}
}
