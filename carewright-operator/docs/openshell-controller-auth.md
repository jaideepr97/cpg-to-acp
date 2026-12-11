# SandboxRequest controller authentication to OpenShell

## Implementation status

The controller supports OIDC client credentials over verified TLS, using the
pinned Go SDK's renewable provider. Anonymous access is **not** a fallback:
it requires both `OPENSHELL_AUTH_MODE=none` and `OPENSHELL_DEV_INSECURE=1`.
Missing/invalid secure configuration produces `Ready=False` on SandboxRequests;
the manager can continue serving its other controllers.

**A3 is not complete yet.** The existing prerequisite bootstrap still provisions
an explicitly insecure development gateway. A coordinated gateway/bootstrap
migration and a real, pinned-gateway authentication-refusal CI test are still
required. Do not treat the development bootstrap as a secure installation by
adding this controller configuration alone.

## Security boundary

The administrator configures exactly one gateway endpoint for a controller
process. A request may omit `spec.gateway.endpoint` or repeat that endpoint;
it cannot redirect the controller's credentials elsewhere. Scheme, host, and
port must match (a trailing slash and DNS-host case are normalized). URL
credentials, paths, queries, and fragments are rejected. `gateway.name` is not
supported. These restrictions also cover cleanup of historical gateway locations
stored in status: moving a controller to a different gateway requires draining
its old requests first, not forwarding credentials to arbitrary old endpoints.

Authenticated requests cannot set `spec.gateway.insecure=true`.
`OPENSHELL_GATEWAY_INSECURE=true` is rejected in all modes. A custom gateway CA
is supplied through `OPENSHELL_GATEWAY_CA_FILE`; certificate verification is
never bypassed. HTTPS remains verified in explicit anonymous mode too.

This authenticates sandbox lookup/create/delete, provider registration and
cleanup, profile imports, and service exposure. It does not change Kubernetes
RBAC, application authentication, LLM credentials, or supervisor identities.

## Gateway and identity-provider prerequisites

Provision these **outside the current development bootstrap**:

1. A gateway with TLS enabled and the Service DNS name in the certificate SANs.
   Configure HTTPS-only TLS (`server.tls.enableMtls=false`) when using OIDC
   without transport client certificates. Preserve the gateway's separate
   sandbox/supervisor JWT authentication.
2. Set `server.auth.allowUnauthenticatedUsers=false`, configure the OIDC issuer
   and API-resource audience, and disable mTLS-user fallback unless explicitly
   designed and reviewed. Configure both admin and user role names and the roles
   claim. Leaving the role names empty is authentication-only mode, which is
   too broad for this deployment.
3. A dedicated confidential client/service identity, distinct from bootstrap and
   human administrator identities. Tokens must contain the issuer, audience,
   subject, expiry, and configured user role. Authorize the stable token `sub`
   as **admin of the controller's workspace**, not platform administrator.
   Sandbox creation needs workspace-user access, but provider creation/updates
   and profile imports need workspace-admin access.
4. If scope enforcement is enabled, grant the controller's required
   `sandbox:read`, `sandbox:write`, `provider:read`, and `provider:write` scopes,
   plus `config:write` when requests select automatic approval mode;
   validate these against every operation in a real-gateway test before rollout.
5. HTTPS discovery and token endpoints trusted by the controller's system roots.
   The pinned SDK does not expose a per-provider custom HTTP trust option.
   For a private issuer CA, install a combined system/issuer CA bundle before
   process startup (for example using `SSL_CERT_FILE`). The gateway's issuer
   trust must also be configured separately. Gateway trust does not implicitly
   authorize an issuer, or vice versa.

Do not mint a gateway API key just because the SDK has `StaticToken()`: that
helper sends a bearer token; it does not configure gateway validation. Sandbox
bootstrap ServiceAccount tokens are not general controller credentials.

## Controller deployment

The optional `config/components/gateway-oidc` Kustomize component mounts the
client Secret and gateway CA without embedding secret values in manifests.
Add it to a copy of your operator deployment overlay:

```yaml
components:
  - ../../components/gateway-oidc
```

Adjust the relative path for your overlay directory. In the operator namespace,
create administrator-managed resources:

- ConfigMap `carewright-openshell-connection`: keys `endpoint` (HTTPS origin),
  `issuer` (HTTPS issuer), `client-id`, `audience`, and optionally `scopes`
  (space-separated).
- Secret `carewright-openshell-controller-auth`: key `client-secret`.
- ConfigMap `carewright-openshell-gateway-ca`: key `ca.crt` (PEM trust bundle).

Create the client Secret from a private local file or your approved secret
manager; do not put its value in YAML, shell arguments, CRs, logs, or Git.
For example, with a file containing the client secret:

```sh
oc -n YOUR_NAMESPACE create secret generic carewright-openshell-controller-auth \
  --from-file=client-secret=/absolute/private/path/client-secret
```

Equivalent environment settings for custom deployment tooling:

| Environment variable | Meaning |
| --- | --- |
| `OPENSHELL_AUTH_MODE` | `oidc` (default), or explicit development-only `none` |
| `OPENSHELL_GATEWAY_ENDPOINT` | Required administrator-approved gateway origin |
| `OPENSHELL_OIDC_ISSUER` | Required HTTPS issuer in OIDC mode |
| `OPENSHELL_OIDC_CLIENT_ID` | Required confidential-client ID |
| `OPENSHELL_OIDC_AUDIENCE` | Required API-resource audience, not necessarily the client ID |
| `OPENSHELL_OIDC_CLIENT_SECRET_FILE` | Required mounted Secret file path |
| `OPENSHELL_OIDC_SCOPES` | Optional space-separated requested scopes |
| `OPENSHELL_GATEWAY_CA_FILE` | Optional PEM gateway CA file; otherwise system trust |
| `OPENSHELL_DEV_INSECURE` | Must equal `1` to acknowledge anonymous development mode |

Connection configuration is initialized once on first use and requires a
controller restart when endpoint, issuer, audience, scopes, or mode changes.
Do not change these via a CR. Apply the environment configuration before
creating SandboxRequests; retrying cannot repair invalid process configuration.

## Renewal and rotation

One renewable auth provider is retained across per-operation SDK connections.
Tokens stay in memory and are reused until the SDK's pre-expiry renewal window.
Each exchange reads the client secret from the projected file again. Mount the
**whole Secret volume**, never a `subPath` or startup environment value.

Rotate by updating the Kubernetes Secret and keeping old/new client secrets
valid at the identity provider during projection and token-renewal overlap.
Existing unexpired tokens remain usable until renewal; secret rotation does not
revoke already-issued tokens. If acquisition/renewal fails, the controller never
falls back to anonymous access. A previously cached valid token can still be
used until renewal is due; an expired token is not sent after failed renewal.

Gateway CA files are re-read when SDK connections are constructed. Issuer system
trust roots may be cached by Go and need a process restart for rotation. Trust
rotation and server certificate expiry/revocation need their own rollout plan;
they are not equivalent to client-secret rotation.

## Status and diagnostics

| Ready condition reason | Meaning |
| --- | --- |
| `GatewayConfigurationInvalid` | Missing configuration, unsupported mode, untrusted request endpoint, or TLS bypass requested |
| `GatewayTLSConfigurationInvalid` | SDK could not load its TLS configuration/CA |
| `GatewayAuthenticationFailed` | Token acquisition/discovery failure or gateway authentication refusal |
| `GatewayPermissionDenied` | Authenticated caller lacks the required authorization |

These errors return sanitized messages to both status and controller-runtime's
error logger. Other SDK status messages are also suppressed. Local credential
profile handling preserves authentication error classification without exposing
its sensitive payload. Runtime TLS handshake/connectivity failures can surface
under operation-level reasons with a sanitized SDK error code; a timeout is not
an authentication refusal.

## Development bootstrap compatibility

The existing development bootstrap does not configure an issuer or authenticated
CLI. To use it intentionally with this controller version, set the **controller
Deployment's** environment as well as the bootstrap invocation's opt-in:

```sh
oc -n YOUR_NAMESPACE set env deployment/carewright-operator-controller-manager \
  OPENSHELL_AUTH_MODE=none OPENSHELL_DEV_INSECURE=1 \
  OPENSHELL_GATEWAY_ENDPOINT=http://YOUR_RELEASE.YOUR_NAMESPACE.svc.cluster.local:8080
```

These are not secure deployment settings. Remove stale `OPENSHELL_OIDC_*` and
`OPENSHELL_GATEWAY_INSECURE` values before selecting anonymous mode; the
controller refuses contradictory configuration. The bootstrap invocation's
environment does not automatically reach the controller Deployment.

## Caller inventory and remaining A3 work

| Caller/path | Required follow-up |
| --- | --- |
| SandboxRequest controller | OIDC/TLS client implemented; validate against real pinned gateway |
| Bootstrap `ensure_openshell()` and compatibility checks | Install/verify TLS and issuer/audience/roles; safely migrate existing releases |
| Bootstrap `ensure_profiles()` CLI | Separate authenticated bootstrap identity, verified TLS through port-forward, workspace creation/membership setup |
| Bootstrap sandbox-service Nginx proxy | Verified HTTPS upstream and gateway CA mount; do not give it controller management tokens |
| Gateway sandbox supervisors | Preserve existing sandbox JWT flow and test TLS connectivity |
| Legacy `deploy/setup/setup-openshell.sh`, component OpenShell scripts, `deploy/lib.sh`, router, verification/loaders | Separate deployment contract and older gateway version; inventory/migrate explicitly rather than silently modifying it |
| Human CLI clients | Authenticate independently; do not reuse the controller's client secret |

CI protocol tests exercise TLS, actual SDK gRPC refusal, OIDC acquisition,
pre-expiry renewal, projected-file secret rotation, token reuse across client
instances, permission denial, untrusted certificate refusal, endpoint binding,
and sanitized controller status. They use fixtures, **not** a production JWT
validator. Run with `go test -race ./internal/gatewayauth ./internal/controller
-run '^TestGateway' -count=1` from the operator module.

The A3 exit test still must install the pinned real gateway and trusted test
issuer; prove signed valid/invalid/expired/wrong-audience token handling,
workspace permissions, authorized create/delete, and refusal from a reachable
unauthorized caller. Require `Unauthenticated` (gRPC 16) or, for a valid identity
without access, `PermissionDenied` (gRPC 7). NetworkPolicy timeouts, mocks alone,
and TLS failures do not satisfy that exit test.
