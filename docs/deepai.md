# DeepAI Code provider

CLIProxyAPI can proxy OpenAI-compatible chat completions through [DeepAI Code](https://deepai.org/) using the `/deepai_code/chat/completions` API.

## Authentication

### Preferred: CLI login

```bash
./cli-proxy-api --deepai-login
```

This starts a local loopback server, opens DeepAI `desktop_auth` in the browser, completes PKCE exchange, and writes a credential file under the auth directory (`deepai-*.json`).

### Management / TUI

- **API key import** (recommended for remote hosts): `POST /v0/management/deepai-import` with `{"api_key":"..."}`.
- **Auth URL**: `GET /v0/management/deepai-auth-url` returns a `desktop_auth` URL. Full PKCE browser login is most reliable via `--deepai-login`; the management flow stores a PKCE verifier and waits for `/deepai/callback` or `/auth-callback` on the proxy port.

## Request headers

Upstream chat calls set:

- `Api-Key: <api_key>`
- Lane headers via `ApplyLaneHeaders`: `X-DeepAI-Code-Theos`, `X-DeepAI-Code-Instance`, `X-DeepAI-Code-Machine`
- Optional `Authorization: Bearer <api_key>`
- After check-in: `X-DeepAI-Code-Check-In` and, when available, `X-DeepAI-Code-Proof`

## Environment

| Variable | Purpose |
| --- | --- |
| `DEEPAI_API_URL` | Model API origin (default `https://api2.deepai.org`) |
| `DEEPAI_AUTH_URL` | Browser auth origin (default `https://api.deepai.org`) |
| `T3CODE_DEEPAI_API2` / `DEEPAI_API2` | Set to `false` to force `https://api.deepai.org` as the API base |
| `DEEPAI_ATTEST_HELPER` | Path to DeepAI Code `resource-monitor --attest` binary for call proofs |
| `DEEPAI_DESKTOP_VERSION` | Desktop version string reported in beacons/proofs |

## Proof helper / Terms of Service

DeepAI restricts third-party clients. Call proof (`X-DeepAI-Code-Proof`) is produced by the attest helper shipped with an installed **DeepAI Code** desktop app (`DEEPAI_ATTEST_HELPER`, or the common Windows install path). Without a valid proof/check-in, upstream may refuse with `check_in_refused` / `machine_required`.

Use this integration only in accordance with DeepAI’s Terms of Service and only with credentials you are authorized to use.

## Models

Static catalog IDs are prefixed with `deepai/` (for example `deepai/glm-5.3-flash`). The wire model id sent upstream has the prefix stripped. Remote refresh: `GET {apiBase}/deepai_code/models`.
