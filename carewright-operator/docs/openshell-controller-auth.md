# SandboxRequest controller authentication to OpenShell

## Supported deployment

The default controller and prerequisite bootstrap mode is **mTLS over verified
HTTPS**. No identity provider is necessary. OIDC client credentials remain an
alternative, explicitly selected mode. Anonymous access is never a fallback:
it requires both `OPENSHELL_AUTH_MODE=none` and `OPENSHELL_DEV_INSECURE=1`.
Missing or invalid connection settings fail SandboxRequests closed while the
manager can continue serving its other controllers.

This authenticates all OpenShell operations performed by the SandboxRequest
controller: sandbox lookup/create/delete, provider registration and cleanup,
profile import, and service exposure. It does not replace Kubernetes RBAC,
NetworkPolicy, application authentication, or provider/LLM credentials.

## Security architecture and certificate issuance

```mermaid
flowchart TB
    subgraph Issuance["Replaceable issuance: outside the controller"]
        Dev["Development bootstrap: two local CAs"]
        Prod["Production: enterprise PKI / cert-manager"]
    end
    Issuance --> Server["Server leaf Secret + public server CA"]
    Issuance --> Clients["Dedicated controller, bootstrap and peer client leaves"]
    Issuance --> ClientCA["Public management-client CA"]
    Server --> Gateway["OpenShell gateway: TLS + API authentication"]
    ClientCA --> Gateway
    Clients --> Controller["SandboxRequest controller"]
    Clients --> CLI["Bootstrap CLI: separate identity"]
    Controller <-->|"HTTPS / mTLS: gateway verifies client, controller verifies server"| Gateway
    CLI <-->|"HTTPS / mTLS"| Gateway
    Trust["Public server CA ConfigMap"] --> Controller
    Trust --> Proxy["Service proxy: no management key"]
    Proxy -->|"Verified HTTPS; workload virtual host"| Gateway
    Gateway -->|"Kubernetes API / RBAC"| Sandbox["AgentSandbox / supervisor"]
    Sandbox -->|"Server-verified TLS + sandbox JWT, not controller cert"| Gateway
    NP["NetworkPolicy: reachability, not identity"] -.-> Controller
    NP -.-> Proxy
    NP -.-> Sandbox
```

A CA **is** needed in this implementation; running a CA service is not. The
development bootstrap generates two self-signed root CAs and uses their private
keys to sign short-lived leaves. The controller and gateway do not generate
and automatically trust each other's certificates. Each trusts explicitly
provisioned issuer certificates. Production replaces the issuance box and
maintains the same projected file interface; the controller never calls a CA.

The separate management-client issuer is important: possession of an ordinary
server certificate must not imply gateway management authority. Use an issuer
whose issuance policy is restricted to approved management identities, not a
broad organizational CA that issues client certificates to unrelated workloads.

**Authentication is not least-privilege authorization.** In the pinned gateway
0.1.3, mTLS identifies a user from the verified certificate CN (OU supplies role
names). Without a separately configured role policy, authenticated management
clients have broad gateway authority. The bootstrap deliberately uses a
restricted management issuer, not workspace-scoped roles. Treat controller,
bootstrap, and gateway-peer private keys as administrative credentials. For
shared/multi-tenant production use, independently configure/test authorization
or use the OIDC mode below; do not infer least privilege from mTLS alone.

The gateway also serves sandbox JWT clients and workload HTTP routes. Its TLS
listener therefore requests, but does not universally require, a client
certificate. Enforcement for management RPCs occurs in gateway authentication:
a reachable caller without a verified management identity receives gRPC
`Unauthenticated` (16). A successful TLS handshake alone is not authorization.
The health listener on port 8081 intentionally remains unauthenticated HTTP.

## File interface and deployment

Add **one** of `config/components/gateway-mtls` or
`config/components/gateway-oidc` to an operator overlay, never both. The
`jrao-carewright` overlay already includes mTLS. The mTLS component mounts:

| Resource | Required keys / purpose |
| --- | --- |
| ConfigMap `carewright-openshell-connection` | `endpoint`: administrator-approved HTTPS origin |
| Secret `carewright-openshell-controller-tls` | `tls.crt` certificate chain, `tls.key` matching private key |
| ConfigMap `carewright-openshell-gateway-ca` | `ca.crt`: public server CA PEM bundle |

Equivalent environment configuration:

| Variable | Meaning |
| --- | --- |
| `OPENSHELL_AUTH_MODE` | `mtls` (default), `oidc`, or development-only `none` |
| `OPENSHELL_GATEWAY_ENDPOINT` | Required administrator-approved gateway origin |
| `OPENSHELL_MTLS_CERT_FILE` | Client certificate chain PEM path (mTLS) |
| `OPENSHELL_MTLS_KEY_FILE` | Client private-key PEM path (mTLS) |
| `OPENSHELL_GATEWAY_CA_FILE` | Server CA bundle path; otherwise system trust |
| `OPENSHELL_OIDC_ISSUER` | HTTPS issuer (OIDC only) |
| `OPENSHELL_OIDC_CLIENT_ID` | Confidential-client ID (OIDC only) |
| `OPENSHELL_OIDC_AUDIENCE` | API-resource audience (OIDC only) |
| `OPENSHELL_OIDC_CLIENT_SECRET_FILE` | Projected client-secret file (OIDC only) |
| `OPENSHELL_OIDC_SCOPES` | Optional space-separated scopes (OIDC only) |
| `OPENSHELL_DEV_INSECURE` | Must equal `1` to acknowledge anonymous development mode |

Do not mix mTLS and OIDC credential settings. Do not mount CA signing keys into
the controller or gateway. The SDK uses `NoAuth()` in mTLS mode only to omit
bearer metadata; client identity is supplied by TLS, not anonymous access.

The administrator selects exactly one gateway endpoint per controller process.
CRs may omit `spec.gateway.endpoint` or repeat it, not redirect credentials.
Scheme, host, and port must match; trailing slash and DNS case are normalized.
URL credentials, paths, queries, fragments, `gateway.name`, and authenticated
`spec.gateway.insecure=true` are rejected. These restrictions cover historical
status cleanup too: drain requests against the old gateway before changing
endpoint. `OPENSHELL_GATEWAY_INSECURE=true` is rejected in every mode.

Endpoint, mode, and configured file paths are fixed on first use and require a
controller restart to change. **File contents** do not: mounted credentials and
gateway trust are reloaded for each new per-operation SDK connection. Whole
Secret/ConfigMap volumes are required, never `subPath` mounts or key bytes in
environment variables. Missing or mismatched renewed keys fail closed; old
credentials are not silently retained. Error status/logs omit sensitive paths,
credential values and upstream response bodies.

## Development bootstrap and external PKI

`bootstrap-prerequisites.sh` defaults to `OPENSHELL_AUTH_MODE=mtls` and
`OPENSHELL_PKI_MODE=bootstrap`. It creates these five runtime Secrets:

| Default Secret name | Contents |
| --- | --- |
| `carewright-openshell-server-tls` | `tls.crt`, `tls.key`: serverAuth leaf with gateway Service FQDN SAN; `ca.crt`: server trust bundle |
| `carewright-openshell-client-ca` | `ca.crt`: public restricted management-client trust bundle |
| `carewright-openshell-controller-tls` | `tls.crt`, `tls.key`: controller clientAuth leaf; `ca.crt`: server trust bundle |
| `carewright-openshell-bootstrap-tls` | Same keys, independent bootstrap clientAuth identity |
| `carewright-openshell-peer-tls` | Same keys, independent gateway peer clientAuth identity |

Development leaves last 30 days by default (`OPENSHELL_CERT_DAYS`); roots last
10 years. This is initial development issuance, **not automatic renewal**.
Bootstrap stores root signing keys in `carewright-openshell-bootstrap-ca` for
recovery, but never mounts that Secret in runtime Pods. This is not a strong
isolation boundary: namespace Secret readers, including the current operator
RBAC, can access it. Production should keep signing keys outside the application
namespace and use external issuance. Back up or retire the development signing
Secret according to your environment's security policy.

For production or an existing PKI:

1. Issue separate server and restricted management-client chains. Provision the
   five runtime Secrets above through cert-manager/your secret delivery system.
   Client leaves require clientAuth EKU, server leaves serverAuth EKU and
   `$RELEASE.$NAMESPACE.svc.cluster.local` SAN. Use non-CA leaves. `ca.crt` in
   each client Secret is **server** trust, not the client issuing CA.
2. Run bootstrap with `OPENSHELL_PKI_MODE=external`. It validates/reuses these
   resources and publishes the public gateway CA and endpoint ConfigMaps.
   It needs no CA private keys and performs no certificate issuance. It still
   provisions the gateway's separate JWT signing Secret if absent.
3. If the server leaf lacks the development loopback SAN, set
   `OPENSHELL_BOOTSTRAP_ENDPOINT=https://REACHABLE_CERTIFICATE_DNS:PORT` for the
   CLI, using an HTTPS name reachable from the bootstrap host. Never use `-k`.
4. Install the operator with the same mTLS component. No issuer-specific logic
   or controller rebuild is necessary.

Secret-name overrides are available as `OPENSHELL_SERVER_TLS_SECRET`,
`OPENSHELL_CLIENT_CA_SECRET`, `OPENSHELL_CONTROLLER_TLS_SECRET`,
`OPENSHELL_BOOTSTRAP_TLS_SECRET`, `OPENSHELL_PEER_TLS_SECRET`, and
`OPENSHELL_BOOTSTRAP_CA_SECRET`. Names must be distinct. If you customize the
controller Secret name, patch the operator component's Secret reference too.
Changing a bootstrap environment variable alone does not change the operator.

Bootstrap disables the chart PKI hook and cert-manager integration to use these
explicit Secrets; the hook otherwise changes which CA the gateway mounts. It
enables TLS, mTLS user authentication, and refuses unauthenticated users. The
bootstrap CLI gets only its own leaf/key and public server CA in isolated,
temporary CLI state. The proxy gets public server trust only. The pinned chart
projects **only `ca.crt`** from the peer Secret into supervisors; management
private keys are not delivered to ordinary sandbox workloads. Supervisors keep
their separate bootstrap/sandbox JWT flow.

Reruns validate rather than overwrite existing PKI. A partial set of Secrets,
wrong purpose/hostname/key, or conflicting published trust is refused. This is
intentional: bootstrap must not accidentally replace a trust root on a rerun.

### Migration from plaintext

Drain/delete all SandboxRequests **and** AgentSandbox resources with the old
controller/gateway configuration first (including finalizers and provider
cleanup). Back up needed workspace data. For a same-version Helm-managed
plaintext gateway, rerun with `OPENSHELL_MIGRATE_GATEWAY=1`; bootstrap refuses
migration without this flag or with outstanding resources. Existing OIDC
releases require a separately reviewed migration; they are not silently
converted. Non-Helm secure gateways are not adopted. Older chart versions must
be upgraded separately first.

Then install the mTLS operator component, update pipeline gateway URLs to HTTPS
and `insecure: false`, and remove stale OIDC/development environment settings
before recreating requests. Do not expect old HTTP status endpoints to be
cleaned up by a controller now bound to an HTTPS origin. Rollback is an explicit,
coordinated operator and gateway change, never automatic downgrade.

### Rotation and revocation

For leaf renewal, update the certificate/key together in the existing Secret.
The next controller connection sees the projected generation. File symlinks
are resolved and the pair validated before SDK creation. Concurrent projection
changes can fail closed and retry; no old credential is a fallback. Gateway
TLS files have an upstream file watcher; validate reload in your deployment or
roll the gateway after projection before depending on it. The bootstrap CLI is
short-lived and reloads credentials on its next run.

For CA rollover, first distribute overlapping old/new **public trust** to all
verifiers (controller, gateway client trust, proxy, peer/supervisor server
trust), then renew leaves, then remove old trust after connections have drained.
Reload/restart proxy and supervisor consumers as needed; these are not
controller-managed rotation. Keep the public CA ConfigMap and client Secrets'
`ca.crt` consistent before rerunning bootstrap.

Removing a leaf from a Secret does not revoke an issued certificate. No CRL/OCSP
or immediate per-leaf revocation is implemented here. Prefer short-lived leaves;
for compromise, rotate the affected restricted issuer/trust and drain existing
connections. Certificate expiry still needs operational alerting and renewal.

## OIDC alternative

The `gateway-oidc` component consumes ConfigMap `carewright-openshell-connection`
keys `endpoint`, `issuer`, `client-id`, `audience`, optional `scopes`; Secret
`carewright-openshell-controller-auth` key `client-secret`; and the same public
gateway CA ConfigMap. Provision the gateway and provider separately: this
bootstrap supports mTLS or explicit development anonymous mode, not OIDC.

Configure HTTPS, disable unauthenticated users and unwanted mTLS-user fallback,
set issuer and API-resource audience, configure both admin/user role names and
the roles claim, and authorize the controller's stable `sub` as workspace admin
(not platform admin). Provider updates/profile imports require workspace-admin
access. If scope enforcement is enabled, grant sandbox/provider read/write and
`config:write` when using automatic approval. Test every operation and denial.
Keep bootstrap and human clients independent from the controller identity.

The SDK provider caches tokens in memory and reads the projected client-secret
file again at renewal. Keep old/new secrets valid during projection and renewal
overlap. Failed renewal never falls back to anonymous; already issued tokens
remain usable until renewal. Issuer HTTPS uses system trust (private issuer CAs
must be installed before startup, e.g. via `SSL_CERT_FILE`). Gateway trust does
not configure issuer trust. System-root changes can require process restart.

## Status, caller inventory and validation

| Ready reason | Meaning |
| --- | --- |
| `GatewayConfigurationInvalid` | Missing/contradictory settings, untrusted endpoint, or TLS bypass |
| `GatewayTLSConfigurationInvalid` | Cannot load client certificate/key or gateway trust |
| `GatewayAuthenticationFailed` | OIDC acquisition failure or gateway authentication refusal |
| `GatewayPermissionDenied` | Verified caller lacks authorization |

Runtime TLS/connectivity failures can have sanitized operation-level reasons;
a timeout or handshake failure is **not** proof of API authentication refusal.

| Caller/path | State / remaining scope |
| --- | --- |
| SandboxRequest controller | mTLS default, OIDC alternative; endpoint binding and safe status |
| Operator prerequisite bootstrap / profile CLI | mTLS, separate bootstrap identity, verified server trust |
| Sandbox-service Nginx proxy | Verified HTTPS upstream; no management certificate; in-cluster HTTP inbound remains |
| Gateway peer and supervisors | Dedicated peer identity; supervisor public CA/JWT flow preserved by chart configuration |
| Human CLI | Issue an independent identity; never borrow controller credentials |
| Legacy root `deploy/setup/setup-openshell.sh`, component OpenShell scripts, `deploy/lib.sh`, router and loaders | Separate older deployment contract, unchanged; not covered by this bootstrap migration |

CI runs fixture transport/status/rotation tests plus `scripts/test-openshell-pki.sh`
for external provisioning, validation, proxy rendering and migration guards.
`scripts/test-gateway-mtls.sh` downloads/checksums the real **0.1.3** gateway and
matching CLI, and runs the gateway with its built-in Kubernetes driver against
a temporary envtest API server. It requires reachable anonymous sandbox create/delete to return gRPC
16, verifies the controller mTLS identity, zero anonymous create side effects,
authenticated CLI profile lint/import/list through the actual bootstrap wrapper,
and an authenticated create reaching/persisting an AgentSandbox CR. It then
expects the specific missing gated-workload-Pod failure and rollback because
envtest has no AgentSandbox controller/kubelet. This is **not** a successful
running-workload create/delete test. Full OpenShift rollout, supervisor JWT,
proxy routing and production CA reload remain deployment acceptance tests; do not mark the entire A3 rollout complete from envtest alone.
