// Copyright 2026. Licensed under the Apache License, Version 2.0.

package gatewayauth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	openshellv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestGatewayPinnedMTLS exercises real gateway authentication and the built-in
// Kubernetes driver. Envtest runs no kubelet: this tests API persistence, not
// sandbox workload readiness or the supervisor JWT lifecycle.
func TestGatewayPinnedMTLS(t *testing.T) {
	binary := os.Getenv("OPENSHELL_GATEWAY_TEST_BINARY")
	if binary == "" {
		t.Skip("set OPENSHELL_GATEWAY_TEST_BINARY to the pinned 0.1.3 gateway")
	}
	version, err := exec.Command(binary, "--version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(version)) != "openshell-gateway 0.1.3" {
		t.Fatalf("expected pinned gateway 0.1.3: %s %v", version, err)
	}
	directory := testPKI(t)
	cluster, config := pinnedGatewayCluster(t)
	writeGatewayKubeconfig(t, directory, config)
	endpoint := startPinnedGateway(t, binary, directory)
	connection, err := New(mtlsConfig(directory, endpoint))
	if err != nil {
		t.Fatal(err)
	}
	sdk := testSDK(t, connection)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	waitGatewayHealthy(t, ctx, sdk)
	t.Run("bootstrap CLI", func(t *testing.T) { testPinnedBootstrapCLI(t, ctx, directory, endpoint) })
	anonymous, err := New(Config{Mode: ModeNone, DevInsecure: true, Endpoint: endpoint, CAFile: filepath.Join(directory, "server-ca.crt")})
	if err != nil {
		t.Fatal(err)
	}
	guest := testSDK(t, anonymous)
	spec := &openshellv1.SandboxSpec{Template: &openshellv1.SandboxTemplate{Image: "quay.io/carewright/auth-test:never-pulled"}}
	_, err = guest.Sandboxes().Create(ctx, "default", "unauthorized", spec)
	if !openshellv1.IsUnauthenticated(err) {
		t.Fatalf("reachable anonymous create must return gRPC Unauthenticated, got %v", err)
	}
	assertSandboxCount(t, ctx, cluster, 0)
	user, err := sdk.Health().GetCurrentUser(ctx)
	if err != nil {
		t.Fatalf("authenticated identity: %v", err)
	}
	if user.Subject != "carewright-controller" || user.IdentityProvider != "mtls" {
		t.Fatalf("unexpected authenticated identity: %+v", user)
	}
	if _, err := sdk.Workspaces().Create(ctx, "default", nil); err != nil && !openshellv1.IsAlreadyExists(err) {
		t.Fatalf("workspace create: %v", err)
	}
	created := make(chan error, 1)
	go func() {
		_, err := sdk.Sandboxes().Create(ctx, "default", "authorized", spec)
		created <- err
	}()
	// A real API write proves acceptance beyond the authentication boundary.
	// No AgentSandbox controller is present to create the gated workload Pod.
	waitSandboxCount(t, ctx, cluster, 1)
	if _, err := guest.Sandboxes().Delete(ctx, "default", "authorized"); !openshellv1.IsUnauthenticated(err) {
		t.Fatalf("anonymous delete must return Unauthenticated, got %v", err)
	}
	assertSandboxCount(t, ctx, cluster, 1)
	select {
	case err := <-created:
		if err == nil || !strings.Contains(err.Error(), "timed out waiting for gated workload Pod") {
			t.Fatalf("expected only the envtest workload limitation after accepted create, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("accepted create did not return the expected workload limitation")
	}
	waitSandboxCount(t, ctx, cluster, 0) // gateway rolls back the incomplete workload
	if _, err := sdk.Sandboxes().Delete(ctx, "default", "authorized"); !openshellv1.IsNotFound(err) {
		t.Fatalf("authenticated delete must see rolled-back sandbox as NotFound: %v", err)
	}
	waitSandboxCount(t, ctx, cluster, 0)
}

func testSDK(t *testing.T, connection *Connection) *openshellv1.Client {
	t.Helper()
	config, err := connection.ClientConfig("", false)
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := openshellv1.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdk.Close() })
	return sdk
}

func pinnedGatewayCluster(t *testing.T) (dynamic.ResourceInterface, *rest.Config) {
	t.Helper()
	preserve := true
	environment := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{{
		ObjectMeta: metav1.ObjectMeta{Name: "sandboxes.agents.x-k8s.io"},
		Spec:       apiextensionsv1.CustomResourceDefinitionSpec{Group: "agents.x-k8s.io", Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "sandboxes", Singular: "sandbox", Kind: "Sandbox", ListKind: "SandboxList"}, Scope: apiextensionsv1.NamespaceScoped, Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1beta1", Served: true, Storage: true, Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}}}}},
	}}}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gateway-auth-test"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	return dynamicClient.Resource(schema.GroupVersionResource{Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes"}).Namespace("gateway-auth-test"), config
}

func writeGatewayKubeconfig(t *testing.T, directory string, config *rest.Config) {
	t.Helper()
	kubeconfig := clientcmdapi.Config{Clusters: map[string]*clientcmdapi.Cluster{"test": {Server: config.Host, CertificateAuthorityData: config.CAData}}, AuthInfos: map[string]*clientcmdapi.AuthInfo{"test": {ClientCertificateData: config.CertData, ClientKeyData: config.KeyData}}, Contexts: map[string]*clientcmdapi.Context{"test": {Cluster: "test", AuthInfo: "test"}}, CurrentContext: "test"}
	data, err := clientcmd.Write(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(directory, "kubeconfig"), data)
}

func startPinnedGateway(t *testing.T, binary, directory string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(directory, "signing.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}))
	writeTestFile(t, filepath.Join(directory, "public.pem"), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER}))
	writeTestFile(t, filepath.Join(directory, "kid"), []byte("gateway-test"))
	config := fmt.Sprintf(`[openshell]
version = 2
[openshell.gateway]
bind_address = %q
compute_driver = "kubernetes"
[openshell.gateway.tls]
cert_path = %q
key_path = %q
client_ca_path = %q
[openshell.gateway.mtls_auth]
enabled = true
[openshell.gateway.auth]
allow_unauthenticated_users = false
[openshell.gateway.gateway_jwt]
signing_key_path = %q
public_key_path = %q
kid_path = %q
[openshell.drivers.kubernetes]
namespace = "gateway-auth-test"
grpc_endpoint = %q
sandbox_uid = 10001
sandbox_gid = 10001
`, address, filepath.Join(directory, "server.crt"), filepath.Join(directory, "server.key"), filepath.Join(directory, "client-ca.crt"), filepath.Join(directory, "signing.pem"), filepath.Join(directory, "public.pem"), filepath.Join(directory, "kid"), "https://"+address)
	path := filepath.Join(directory, "gateway.toml")
	writeTestFile(t, path, []byte(config))
	logFile, err := os.OpenFile(filepath.Join(directory, "gateway.log"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "--config", path, "--db-url", "sqlite:"+filepath.Join(directory, "gateway.db"))
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + directory, "XDG_CONFIG_HOME=" + directory, "XDG_STATE_HOME=" + directory, "KUBECONFIG=" + filepath.Join(directory, "kubeconfig")}
	command.Stdout, command.Stderr = logFile, logFile
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
		_ = logFile.Close()
		if t.Failed() {
			t.Logf("isolated test gateway diagnostics: %s", readTestFile(t, filepath.Join(directory, "gateway.log")))
		}
	})
	return "https://" + address
}

func waitGatewayHealthy(t *testing.T, ctx context.Context, sdk *openshellv1.Client) {
	t.Helper()
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		_, err := sdk.Health().Check(attempt)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("pinned gateway did not become healthy")
}

func sandboxList(t *testing.T, ctx context.Context, client dynamic.ResourceInterface) *unstructured.UnstructuredList {
	t.Helper()
	list, err := client.List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return list
}
func assertSandboxCount(t *testing.T, ctx context.Context, client dynamic.ResourceInterface, count int) {
	t.Helper()
	if got := len(sandboxList(t, ctx, client).Items); got != count {
		t.Fatalf("sandbox side effects: got %d, expected %d", got, count)
	}
}
func waitSandboxCount(t *testing.T, ctx context.Context, client dynamic.ResourceInterface, count int) {
	t.Helper()
	for ctx.Err() == nil {
		if len(sandboxList(t, ctx, client).Items) == count {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out awaiting %d Sandbox resources", count)
}

// Use the exact source-able bootstrap wrapper, not a parallel TLS implementation.
func testPinnedBootstrapCLI(t *testing.T, ctx context.Context, directory, endpoint string) {
	t.Helper()
	binary := os.Getenv("OPENSHELL_CLI_TEST_BINARY")
	if binary == "" {
		t.Skip("set OPENSHELL_CLI_TEST_BINARY to exercise bootstrap CLI")
	}
	version, err := exec.Command(binary, "--version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(version)) != "openshell 0.1.3" {
		t.Fatalf("expected pinned CLI 0.1.3: %s %v", version, err)
	}
	state := t.TempDir()
	if err := os.Symlink(directory, filepath.Join(state, "openshell-pki")); err != nil {
		t.Fatal(err)
	}
	library, err := filepath.Abs("../../scripts/lib/openshell-pki.sh")
	if err != nil {
		t.Fatal(err)
	}
	profile := strings.ReplaceAll(string(readTestFile(t, "../../config/bootstrap/profiles/carewright-openai.yaml.tmpl")), "__LLM_HOST__", "api.example.test")
	profile = strings.ReplaceAll(profile, "__LLM_PORT__", "443")
	writeTestFile(t, filepath.Join(state, "profile.yaml"), []byte(profile))
	command := exec.CommandContext(ctx, "bash", "-c", `
 set -Eeuo pipefail
 source "$1"
 temporary_dir="$2"; openshell_cli="$3"; endpoint="$4"; gateway_auth_mode=mtls
 openshell_prepare_bootstrap_cli
 openshell_profile_cli provider profile list --gateway-endpoint "$endpoint" --workspace default -o json
 openshell_profile_cli provider profile lint --file "$temporary_dir/profile.yaml" --gateway-endpoint "$endpoint" --workspace default
 openshell_profile_cli provider profile import --file "$temporary_dir/profile.yaml" --gateway-endpoint "$endpoint" --workspace default
 openshell_profile_cli provider profile list --gateway-endpoint "$endpoint" --workspace default -o json
 `, "cli-test", library, state, binary, endpoint)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + state}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("bootstrap CLI mTLS profile path: %v %s", err, output)
	}
	if !strings.Contains(string(output), "carewright-openai") {
		t.Fatalf("profile was not imported: %s", output)
	}
}
