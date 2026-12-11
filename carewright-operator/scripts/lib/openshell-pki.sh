#!/usr/bin/env bash
# Replaceable development issuance/provisioning. The controller consumes files
# only; it never imports this library, generates certificates, or calls a CA.

openshell_generate_pki() (
  set -Eeuo pipefail
  umask 077
  local directory="$1" dns="$2" days="${OPENSHELL_CERT_DAYS:-30}"
  [[ "$dns" =~ ^[A-Za-z0-9.-]+$ && "$days" =~ ^[0-9]+$ ]] && ((days > 0 && days <= 3650)) || return 1
  mkdir -p "$directory" || return 1
  local authority identity purpose
  for authority in server client; do
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
      -keyout "$directory/$authority-ca.key" -out "$directory/$authority-ca.crt" \
      -days 3650 -subj "/CN=Carewright $authority CA" \
      -addext 'basicConstraints=critical,CA:TRUE,pathlen:0' \
      -addext 'keyUsage=critical,keyCertSign,cRLSign' >/dev/null 2>&1 || return 1
  done
  for identity in server controller bootstrap peer; do
    authority=client; purpose=clientAuth
    if [[ "$identity" == server ]]; then authority=server; purpose=serverAuth; fi
    openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
      -keyout "$directory/$identity.key" -out "$directory/$identity.csr" \
      -subj "/CN=carewright-$identity" >/dev/null 2>&1 || return 1
    {
      printf 'basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=%s\n' "$purpose"
      if [[ "$identity" == server ]]; then
        printf 'subjectAltName=DNS:%s,DNS:localhost,IP:127.0.0.1\n' "$dns"
      fi
    } >"$directory/$identity.ext" || return 1
    openssl x509 -req -in "$directory/$identity.csr" -CA "$directory/$authority-ca.crt" \
      -CAkey "$directory/$authority-ca.key" -set_serial "0x$(openssl rand -hex 16)" \
      -out "$directory/$identity.crt" -days "$days" -sha256 \
      -extfile "$directory/$identity.ext" >/dev/null 2>&1 || return 1
  done
)

openshell_validate_pair() (
  set -Eeuo pipefail
  umask 077
  local cert="$1" key="$2" ca="$3" purpose="$4" temporary
  temporary="$(mktemp -d)" || return 1
  trap 'rm -r -- "$temporary"' EXIT
  openssl verify -purpose "$purpose" -CAfile "$ca" -untrusted "$cert" "$cert" >/dev/null 2>&1 || return 1
  openssl x509 -in "$cert" -pubkey -noout >"$temporary/cert.pub" 2>/dev/null || return 1
  openssl pkey -in "$key" -pubout >"$temporary/key.pub" 2>/dev/null || return 1
  cmp -s "$temporary/cert.pub" "$temporary/key.pub" || return 1
  local required_eku
  case "$purpose" in
    sslclient) required_eku='TLS Web Client Authentication' ;;
    sslserver) required_eku='TLS Web Server Authentication' ;;
    *) return 1 ;;
  esac
  openssl x509 -in "$cert" -noout -ext extendedKeyUsage 2>/dev/null | grep -F "$required_eku" >/dev/null
)

openshell_pki_settings() {
  openshell_pki_mode="${OPENSHELL_PKI_MODE:-bootstrap}"
  server_tls_secret="${OPENSHELL_SERVER_TLS_SECRET:-carewright-openshell-server-tls}"
  client_ca_secret="${OPENSHELL_CLIENT_CA_SECRET:-carewright-openshell-client-ca}"
  controller_tls_secret="${OPENSHELL_CONTROLLER_TLS_SECRET:-carewright-openshell-controller-tls}"
  bootstrap_tls_secret="${OPENSHELL_BOOTSTRAP_TLS_SECRET:-carewright-openshell-bootstrap-tls}"
  peer_tls_secret="${OPENSHELL_PEER_TLS_SECRET:-carewright-openshell-peer-tls}"
  bootstrap_ca_secret="${OPENSHELL_BOOTSTRAP_CA_SECRET:-carewright-openshell-bootstrap-ca}"
  [[ "$openshell_pki_mode" == bootstrap || "$openshell_pki_mode" == external ]] || die 'OPENSHELL_PKI_MODE must be bootstrap or external'
  local name
  for name in "$server_tls_secret" "$client_ca_secret" "$controller_tls_secret" "$bootstrap_tls_secret" "$peer_tls_secret" "$bootstrap_ca_secret"; do
    [[ "$name" =~ ^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$ ]] || die 'Invalid OpenShell PKI Secret name'
  done
  [[ "$(printf '%s\n' "$server_tls_secret" "$client_ca_secret" "$controller_tls_secret" "$bootstrap_tls_secret" "$peer_tls_secret" "$bootstrap_ca_secret" | sort -u | wc -l | tr -d ' ')" == 6 ]] || die 'OpenShell PKI Secret names must be distinct'
}

openshell_secret_file() {
  # jq decodes bytes without putting private material into shell arguments.
  oc -n "$namespace" get secret "$1" -o json | jq -erj --arg key "$2" '.data[$key] | select(type == "string" and length > 0) | @base64d' >"$3" \
    || die "OpenShell PKI Secret $1 lacks required key $2"
  [[ -s "$3" ]] || die "OpenShell PKI Secret $1 has empty key $2"
}

openshell_create_tls_secret() {
  oc -n "$namespace" create secret generic "$1" --type=kubernetes.io/tls \
    --from-file="tls.crt=$2" --from-file="tls.key=$3" --from-file="ca.crt=$4" >/dev/null
}

ensure_openshell_pki() {
  local directory="$temporary_dir/openshell-pki" name count=0
  mkdir -p "$directory"
  chmod 700 "$directory"
  for name in "$server_tls_secret" "$client_ca_secret" "$controller_tls_secret" "$bootstrap_tls_secret" "$peer_tls_secret"; do
    if exists secret "$name"; then count=$((count + 1)); fi
  done
  if ((count == 0)) && [[ "$openshell_pki_mode" == bootstrap ]]; then
    exists secret "$bootstrap_ca_secret" && die 'CA exists but leaf/trust Secrets are missing; restore PKI rather than silently reissuing'
    log 'Issuing development OpenShell server and dedicated management-client certificates'
    openshell_generate_pki "$directory" "$release.$namespace.svc.cluster.local" || die 'OpenShell certificate issuance failed'
    oc -n "$namespace" create secret generic "$bootstrap_ca_secret" \
      --from-file="server-ca.crt=$directory/server-ca.crt" --from-file="server-ca.key=$directory/server-ca.key" \
      --from-file="client-ca.crt=$directory/client-ca.crt" --from-file="client-ca.key=$directory/client-ca.key" >/dev/null
    openshell_create_tls_secret "$server_tls_secret" "$directory/server.crt" "$directory/server.key" "$directory/server-ca.crt"
    oc -n "$namespace" create secret generic "$client_ca_secret" --from-file="ca.crt=$directory/client-ca.crt" >/dev/null
    openshell_create_tls_secret "$controller_tls_secret" "$directory/controller.crt" "$directory/controller.key" "$directory/server-ca.crt"
    openshell_create_tls_secret "$bootstrap_tls_secret" "$directory/bootstrap.crt" "$directory/bootstrap.key" "$directory/server-ca.crt"
    # The chart mounts only ca.crt from this Secret into supervisors. The peer
    # private key remains gateway-only; ordinary workloads get no management key.
    openshell_create_tls_secret "$peer_tls_secret" "$directory/peer.crt" "$directory/peer.key" "$directory/server-ca.crt"
  elif ((count != 5)); then
    die 'OpenShell PKI is incomplete; preprovision all five runtime Secrets or restore the missing resources'
  fi
  # Validate both externally supplied and reused material; never replace an
  # existing CA, cert, or key merely because bootstrap was rerun.
  openshell_secret_file "$server_tls_secret" ca.crt "$directory/server-ca.crt"
  openshell_secret_file "$client_ca_secret" ca.crt "$directory/client-ca.crt"
  openshell_secret_file "$server_tls_secret" tls.crt "$directory/server.crt"
  openshell_secret_file "$server_tls_secret" tls.key "$directory/server.key"
  if openssl verify -purpose sslserver -CAfile "$directory/client-ca.crt" -untrusted "$directory/server.crt" "$directory/server.crt" >/dev/null 2>&1; then
    die 'Gateway server and management-client trust must use separate issuing authorities'
  fi
  openshell_validate_pair "$directory/server.crt" "$directory/server.key" "$directory/server-ca.crt" sslserver || die 'Gateway server certificate/key/trust validation failed'
  openssl x509 -in "$directory/server.crt" -checkhost "$release.$namespace.svc.cluster.local" -noout >/dev/null 2>&1 || die 'Gateway certificate does not cover its Service DNS name'
  for name in controller bootstrap peer; do
    local secret
    case "$name" in controller) secret="$controller_tls_secret";; bootstrap) secret="$bootstrap_tls_secret";; peer) secret="$peer_tls_secret";; esac
    openshell_secret_file "$secret" tls.crt "$directory/$name.crt"
    openshell_secret_file "$secret" tls.key "$directory/$name.key"
    openshell_secret_file "$secret" ca.crt "$directory/$name-server-ca.crt"
    cmp -s "$directory/server-ca.crt" "$directory/$name-server-ca.crt" || die "OpenShell $name gateway trust differs"
    openshell_validate_pair "$directory/$name.crt" "$directory/$name.key" "$directory/client-ca.crt" sslclient || die "OpenShell $name certificate/key/trust validation failed"
  done
  # Reject CA credentials accidentally supplied as client leaves.
  for name in server controller bootstrap peer; do
    openssl x509 -in "$directory/$name.crt" -noout -text | grep 'CA:FALSE' >/dev/null || die 'OpenShell identities must be non-CA leaf certificates'
  done
  ensure_openshell_public_config "$directory"
  ensure_openshell_jwt
}

ensure_openshell_public_config() {
  local directory="$1" name=carewright-openshell-gateway-ca
  if exists configmap "$name"; then
    oc -n "$namespace" get configmap "$name" -o json | jq -erj '.data["ca.crt"]' >"$directory/published-ca.crt"
    cmp -s "$directory/server-ca.crt" "$directory/published-ca.crt" || die 'Published gateway CA differs; rotate trust explicitly before rerunning'
  else
    oc -n "$namespace" create configmap "$name" --from-file="ca.crt=$directory/server-ca.crt" >/dev/null
  fi
  name=carewright-openshell-connection
  if exists configmap "$name"; then
    oc -n "$namespace" get configmap "$name" -o json | jq -e --arg endpoint "https://$release.$namespace.svc.cluster.local:8080" '.data.endpoint == $endpoint' >/dev/null || die 'Existing controller connection ConfigMap points to a different gateway'
  else
    oc -n "$namespace" create configmap "$name" --from-literal="endpoint=https://$release.$namespace.svc.cluster.local:8080" >/dev/null
  fi
}

ensure_openshell_jwt() {
  local name="${release}-jwt-keys" directory="$temporary_dir/openshell-pki"
  if exists secret "$name"; then
    oc -n "$namespace" get secret "$name" -o json | jq -e '.data | .["signing.pem"] and .["public.pem"] and .kid' >/dev/null || die 'Existing gateway JWT Secret is incomplete'
    return
  fi
  openssl genpkey -algorithm Ed25519 -out "$directory/signing.pem" >/dev/null 2>&1
  openssl pkey -in "$directory/signing.pem" -pubout -out "$directory/public.pem" >/dev/null 2>&1
  openssl rand -hex 16 | tr -d '\n' >"$directory/kid"
  oc -n "$namespace" create secret generic "$name" --from-file="signing.pem=$directory/signing.pem" \
    --from-file="public.pem=$directory/public.pem" --from-file="kid=$directory/kid" >/dev/null
}

openshell_write_mtls_values() {
  cat >"$1" <<VALUES
pkiInitJob:
  enabled: false
certManager:
  enabled: false
server:
  disableTls: false
  auth:
    allowUnauthenticatedUsers: false
  tls:
    enableMtls: true
    certSecretName: $server_tls_secret
    clientCaSecretName: $client_ca_secret
    clientTlsSecretName: $peer_tls_secret
  sandboxJwt:
    secretDefaultMode: "0440"
gatewayConfig:
  openshell.gateway.mtls_auth:
    enabled: true
  openshell.gateway.auth:
    allow_unauthenticated_users: false
VALUES
}

openshell_prepare_bootstrap_cli() {
  local directory="$temporary_dir/cli-config/openshell/gateways/carewright-bootstrap/mtls"
  mkdir -p "$directory"
  chmod 700 "$directory"
  cp "$temporary_dir/openshell-pki/bootstrap.crt" "$directory/tls.crt"
  cp "$temporary_dir/openshell-pki/bootstrap.key" "$directory/tls.key"
  cp "$temporary_dir/openshell-pki/server-ca.crt" "$directory/ca.crt"
  chmod 600 "$directory/"*
}

openshell_profile_cli() {
  if [[ "$gateway_auth_mode" == mtls ]]; then
    # Isolated CLI state, no saved user/OIDC credentials, no private keys in argv.
    XDG_CONFIG_HOME="$temporary_dir/cli-config" OPENSHELL_GATEWAY=carewright-bootstrap \
      OPENSHELL_GATEWAY_INSECURE=false "$openshell_cli" "$@"
  else
    "$openshell_cli" "$@"
  fi
}

openshell_require_migration() {
  [[ "$gateway_auth_mode" == mtls && "${OPENSHELL_MIGRATE_GATEWAY:-0}" == 1 ]] || die 'Gateway settings differ; drain requests and use OPENSHELL_MIGRATE_GATEWAY=1 for an explicit TLS migration'
  # Helm reuse must not carry an existing OIDC identity/authorization policy into
  # an mTLS deployment. Such installations require a separately reviewed change.
  helm get values "$release" -n "$namespace" -o json | jq -e '
    ((.server.oidc.issuer // "") == "") and
    ((.gatewayConfig["openshell.gateway.oidc"].issuer // "") == "")
  ' >/dev/null || die 'Existing OIDC gateway requires a separately reviewed migration'
  local resource
  for resource in sandboxrequests.apps.carewright.io sandboxes.agents.x-k8s.io; do
    if oc get crd "$resource" >/dev/null 2>&1; then
      oc -n "$namespace" get "$resource" -o json | jq -e '.items | length == 0' >/dev/null || die "Drain/delete $resource using the old gateway configuration before migration"
    fi
  done
}

openshell_helm_auth_compatible() {
  if [[ "$gateway_auth_mode" == none ]]; then
    helm get values "$release" -n "$namespace" -o json | jq -e --arg ns "$namespace" --arg release "$release" '
      .fullnameOverride == $release and .server.sandboxNamespace == $ns and
      .server.disableTls == true and .server.auth.allowUnauthenticatedUsers == true
    ' >/dev/null
  else
    helm get values "$release" -n "$namespace" -o json | jq -e \
      --arg ns "$namespace" --arg release "$release" --arg server "$server_tls_secret" \
      --arg ca "$client_ca_secret" --arg peer "$peer_tls_secret" '
      .fullnameOverride == $release and .server.sandboxNamespace == $ns and
      .server.disableTls == false and .server.auth.allowUnauthenticatedUsers == false and
      .server.tls.enableMtls == true and .server.tls.certSecretName == $server and
      .server.tls.clientCaSecretName == $ca and .server.tls.clientTlsSecretName == $peer and
      .pkiInitJob.enabled == false and .certManager.enabled == false and
      .gatewayConfig["openshell.gateway.mtls_auth"].enabled == true and
      .gatewayConfig["openshell.gateway.auth"].allow_unauthenticated_users == false and
      ((.server.oidc.issuer // "") == "") and
      ((.gatewayConfig["openshell.gateway.oidc"].issuer // "") == "")
    ' >/dev/null
  fi
}

# Render public upstream trust only. No management credentials enter Nginx.
openshell_render_service_proxy() {
  local scheme=http ca_optional=true
  if [[ "$gateway_auth_mode" == mtls ]]; then scheme=https; ca_optional=false; fi
  sed -e "s/__NAMESPACE__/$namespace/g" \
      -e "s/__RELEASE__/$release/g" \
      -e "s|__PROXY_IMAGE__|$service_proxy_image|g" \
      -e "s/__GATEWAY_SCHEME__/$scheme/g" \
      -e "s/__CA_OPTIONAL__/$ca_optional/g" \
      "$repo_dir/config/bootstrap/openshell-service-proxy.yaml.tmpl" | \
    awk -v mode="$gateway_auth_mode" -v host="$release.$namespace.svc.cluster.local" '
      /__GATEWAY_TLS_CONFIG__/ {
        if (mode == "mtls") {
          print "          proxy_ssl_verify on;"
          print "          proxy_ssl_trusted_certificate /etc/openshell-gateway-ca/ca.crt;"
          print "          proxy_ssl_server_name on;"
          print "          proxy_ssl_name " host ";"
        }
        next
      }
      { print }
    '
}
