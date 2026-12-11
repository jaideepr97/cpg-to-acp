#!/usr/bin/env bash
# Offline bootstrap contracts: no cluster credentials, keys generated only in tmp.
set -Eeuo pipefail
script_dir="$(cd "$(dirname "$0")" && pwd)"
repo_dir="$(cd "$script_dir/.." && pwd)"
source "$script_dir/lib/openshell-pki.sh"
umask 077
temporary_dir="$(mktemp -d)"
trap 'rm -r -- "$temporary_dir"' EXIT
namespace=gateway-test
release=gateway-test-openshell
gateway_auth_mode=mtls
service_proxy_image=example.test/nginx:test
log() { printf '%s\n' "$*"; }
die() { printf '%s\n' "$*" >&2; exit 1; }
expect_refusal() {
  if ( "$@" ) >"$temporary_dir/refusal" 2>&1; then die "Expected refusal: $*"; fi
}
openshell_pki_settings
pki="$temporary_dir/external"
openshell_generate_pki "$pki" "$release.$namespace.svc.cluster.local"
openshell_validate_pair "$pki/controller.crt" "$pki/controller.key" "$pki/client-ca.crt" sslclient
openshell_validate_pair "$pki/server.crt" "$pki/server.key" "$pki/server-ca.crt" sslserver
expect_refusal openshell_validate_pair "$pki/controller.crt" "$pki/server.key" "$pki/client-ca.crt" sslclient
expect_refusal openshell_validate_pair "$pki/server.crt" "$pki/server.key" "$pki/client-ca.crt" sslclient
expect_refusal openshell_validate_pair "$pki/controller.crt" "$pki/controller.key" "$pki/client-ca.crt" sslserver
expect_refusal env OPENSHELL_CERT_DAYS=0 bash -c 'source "$1"; openshell_generate_pki "$2" localhost' pki "$script_dir/lib/openshell-pki.sh" "$temporary_dir/invalid"
# Mock only resource transport; exercise external provisioning validation itself.
mkdir "$temporary_dir/resources"
write_secret() {
  jq -n --rawfile cert "$2" --rawfile key "$3" --rawfile ca "$4" '{data:{"tls.crt":($cert|@base64),"tls.key":($key|@base64),"ca.crt":($ca|@base64)}}' >"$temporary_dir/resources/$1.json"
}
write_secret "$server_tls_secret" "$pki/server.crt" "$pki/server.key" "$pki/server-ca.crt"
write_secret "$controller_tls_secret" "$pki/controller.crt" "$pki/controller.key" "$pki/server-ca.crt"
write_secret "$bootstrap_tls_secret" "$pki/bootstrap.crt" "$pki/bootstrap.key" "$pki/server-ca.crt"
write_secret "$peer_tls_secret" "$pki/peer.crt" "$pki/peer.key" "$pki/server-ca.crt"
jq -n --rawfile ca "$pki/client-ca.crt" '{data:{"ca.crt":($ca|@base64)}}' >"$temporary_dir/resources/$client_ca_secret.json"
jq -n --rawfile ca "$pki/server-ca.crt" '{data:{"ca.crt":$ca}}' >"$temporary_dir/resources/carewright-openshell-gateway-ca.json"
jq -n --arg endpoint "https://$release.$namespace.svc.cluster.local:8080" '{data:{endpoint:$endpoint}}' >"$temporary_dir/resources/carewright-openshell-connection.json"
printf '{"data":{"signing.pem":"fixture","public.pem":"fixture","kid":"fixture"}}' >"$temporary_dir/resources/$release-jwt-keys.json"
exists() { [[ -f "$temporary_dir/resources/$2.json" ]]; }
oc() {
  [[ "$1" == -n && "$2" == "$namespace" && "$3" == get ]] || die 'Unexpected cluster mutation in external mode'
  cat "$temporary_dir/resources/$5.json"
}
openshell_pki_mode=external
ensure_openshell_pki
[[ ! -f "$temporary_dir/openshell-pki/client-ca.key" && ! -f "$temporary_dir/resources/$bootstrap_ca_secret.json" ]] || die 'External mode generated CA signing material'
# Incomplete external material cannot silently fall back to issuance.
mv "$temporary_dir/resources/$controller_tls_secret.json" "$temporary_dir/controller.json"
expect_refusal ensure_openshell_pki
mv "$temporary_dir/controller.json" "$temporary_dir/resources/$controller_tls_secret.json"
# Nginx gets verified public upstream trust, never a client cert or signing key.
for gateway_auth_mode in mtls none; do
  openshell_render_service_proxy >"$temporary_dir/proxy-$gateway_auth_mode.yaml"
  sed -i.bak 's/__CONFIG_SHA__/fixture/' "$temporary_dir/proxy-$gateway_auth_mode.yaml"
  if grep -Eq '__[A-Z_]+__|tls.key|proxy_ssl_certificate' "$temporary_dir/proxy-$gateway_auth_mode.yaml"; then die 'Unsafe/unexpanded proxy render'; fi
  if [[ "$gateway_auth_mode" == mtls ]]; then
    grep -q 'proxy_ssl_verify on' "$temporary_dir/proxy-$gateway_auth_mode.yaml"
    grep -q 'proxy_pass https://' "$temporary_dir/proxy-$gateway_auth_mode.yaml"
  else
    grep -q 'proxy_pass http://' "$temporary_dir/proxy-$gateway_auth_mode.yaml"
  fi
done
gateway_auth_mode=mtls
openshell_write_mtls_values "$temporary_dir/values.yaml"
grep -q 'allowUnauthenticatedUsers: false' "$temporary_dir/values.yaml"
grep -q 'clientCaSecretName: carewright-openshell-client-ca' "$temporary_dir/values.yaml"
grep -q 'openshell.gateway.mtls_auth:' "$temporary_dir/values.yaml"
# A mismatch cannot be implicitly adopted; migration requires a deliberate flag.
expect_refusal openshell_require_migration
OPENSHELL_MIGRATE_GATEWAY=1
helm() { cat "$temporary_dir/helm.json"; }
printf '{"server":{"oidc":{"issuer":"https://existing-issuer.test"}}}' >"$temporary_dir/helm.json"
expect_refusal openshell_require_migration
printf '{}' >"$temporary_dir/helm.json"
oc() {
  if [[ "$1" == get && "$2" == crd ]]; then return 0; fi
  printf '{"items":[{"metadata":{"name":"not-drained"}}]}'
}
expect_refusal openshell_require_migration
oc() {
  if [[ "$1" == get && "$2" == crd ]]; then return 0; fi
  printf '{"items":[]}'
}
openshell_require_migration
printf 'Bootstrap PKI, external issuance, proxy trust, and migration contracts passed\n'
