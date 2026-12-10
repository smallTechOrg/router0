# Deploying router0 to Cloud Run

Two Cloud Run services, deployed by GitHub Actions on every push to `main`
(after CI passes), authenticating to GCP with Workload Identity Federation
(no stored keys):

| Service | Image | What it is |
|---|---|---|
| `router0-gateway` | `Dockerfile` | the Go gateway: OpenAI-compatible `/v1/*`, `/api/*`, `/auth/*`, `/admin/*`. Point your agents at `<gateway-url>/v1`. |
| `router0-dashboard` | `dashboard/Dockerfile` | the Next.js dashboard, proxying API calls to the gateway |

The only stateful dependency is **Postgres** (no Redis).

## One-time setup

```bash
gcloud auth login          # as a project owner
gh auth status             # needs admin on the repo (sets repository variables)

# External/any reachable Postgres:
PROJECT_ID=<project> ZER0_ISSUER=https://zer0.smalltech.in ZER0_TENANT_ORGS=smalltech=<org uuid> \
ZER0_CLIENT_SECRET=<from Zer0> \
DATABASE_URL='postgres://user:pass@host:5432/router0?sslmode=require' \
./deploy/gcp-bootstrap.sh

# ...or an existing Cloud SQL (Postgres) instance in the project:
PROJECT_ID=<project> ZER0_ISSUER=https://zer0.smalltech.in ZER0_TENANT_ORGS=smalltech=<org uuid> \
ZER0_CLIENT_SECRET=<from Zer0> \
CLOUDSQL_INSTANCE=<project>:us-central1:<instance> ./deploy/gcp-bootstrap.sh
```

The script is idempotent. It enables APIs, creates the Artifact Registry repo,
the deploy/runtime service accounts, the Secret Manager secrets (`router0-aes-key`,
`router0-jwt-secret`, `router0-nextauth-secret`, `router0-database-url`,
`router0-mcp-token` and `router0-zer0-client-secret`), the GitHub OIDC trust, and sets the repository variables
the workflow reads. Existing secrets are never overwritten: **never replace
`router0-aes-key` in place**, or every stored provider key (AES-GCM encrypted with it) is
lost. Rotate it as in [Rotating AES_KEY](#rotating-aes_key).

## Deploy

Merge to `main` (or run **Actions → Deploy → Run workflow**). The workflow builds
both images, deploys the gateway (migrations run on startup), smoke-tests
`/health` and checks `/auth/config` reports Sign in with Google, then builds the dashboard with the gateway URL baked in (Next bakes
proxy rewrites at build time), deploys it, smoke-tests its sign-in page `/auth/login`, and prints
both URLs in the run summary.

## Rotating AES_KEY

`AES_KEY` encrypts every stored provider key (`provider_keys` and `admin_provider_keys`,
columns `ciphertext`/`nonce`). Rotate it with the optional `AES_KEY_PREVIOUS` env var
(same format: 64 hex chars). Decryption tries `AES_KEY`, then `AES_KEY_PREVIOUS`;
encryption always uses `AES_KEY`. When `AES_KEY_PREVIOUS` is set, the gateway re-encrypts at
startup every value that only the previous key opens, one transaction per table, and logs
counts per table (`aes rotation: table done` with `scanned`, `reencrypted`,
`already_current`, `undecryptable`). Values neither key opens are left as they are and
counted. The pass is idempotent, so every restart during a rotation is safe.

The workflow mounts `AES_KEY_PREVIOUS` from Secret Manager secret
`router0-aes-key-previous` only while that secret exists (it checks the secret's metadata,
never its value). Run `deploy/gcp-bootstrap.sh` once after pulling this change, so the deploy
SA may read that secret's metadata; without it the workflow warns and does not mount it.

1. **PREVIOUS = old.** Copy the current key into the new secret, then let the runtime SA read it
   (the value goes through a pipe, never to your terminal or shell history):
   ```bash
   gcloud secrets versions access latest --secret router0-aes-key |
     gcloud secrets create router0-aes-key-previous --replication-policy automatic --data-file=-
   gcloud secrets add-iam-policy-binding router0-aes-key-previous \
     --member "serviceAccount:<runtime SA>" --role roles/secretmanager.secretAccessor
   ```
   Run **Deploy**. The log shows `AES_KEY_PREVIOUS: mounting secret`. Both keys are equal, so
   the pass rewrites nothing. Do this before step 2: Cloud Run reads `:latest` at instance
   start, and an instance must never get the new `AES_KEY` without `AES_KEY_PREVIOUS`.
2. **KEY = new.**
   `openssl rand -hex 32 | tr -d '\n' | gcloud secrets versions add router0-aes-key --data-file=-`
3. **Deploy.** Run **Deploy** again, so a new instance starts with both keys and re-encrypts.
4. **Check the counts.**
   `gcloud logging read 'resource.labels.service_name="router0-gateway" AND jsonPayload.msg:"aes rotation"' --limit 20`.
   Every table should show `reencrypted` = the rows under the old key and `undecryptable` = 0
   (or the same count as before the rotation). If a table failed, the log says
   `re-encryption incomplete`; fix the cause and restart. Keep `AES_KEY_PREVIOUS` until it is clean.
5. **Remove PREVIOUS.** `gcloud secrets delete router0-aes-key-previous`, run **Deploy** (the log
   shows `secret router0-aes-key-previous not present`), and disable the old version of
   `router0-aes-key` (`gcloud secrets versions disable <old version> --secret router0-aes-key`).

Outside Cloud Run it is the same: set `AES_KEY_PREVIOUS=<old>` and `AES_KEY=<new>`, restart,
check the counts in the log, then unset `AES_KEY_PREVIOUS` and restart.

## Runtime choices (and why)

- `--max-instances 1` on the gateway: key cooldown state and Gemini 3 thought
  signatures are cached in-process. Postgres stays the source of truth, but
  several instances would briefly disagree and lose signatures across turns.
- Request-based billing (CPU only while a request is in flight): this GCP project's
  org policy (`custom.denyInstanceBilling`) forbids always-allocated CPU. So the
  request log is written synchronously before each request returns
  (`ROUTER0_RECORDER_SYNC=true`), and the 6-hourly catalog refresh may be delayed
  while the service is idle (it also refreshes at start-up, on a model miss, and
  from the Catalog page's Refresh button).
- `--timeout 900`: long streaming completions.
- Provider keys are entered in the dashboard by each org (BYOK); none are deployed.
- `DB_MAX_CONNS` (optional env var) caps the gateway's connection pool.
- Read-only MCP endpoint `POST /mcp` (for the Zer0 master agent) is served by the **gateway** (`router0-gateway`),
  not the dashboard. Secret `router0-mcp-token` (create it before the first deploy that includes it; the bootstrap
  script does) is the bearer token; repo variable `ROUTER0_MCP_ORG` is the org id it is bound to. Without
  `ROUTER0_MCP_ORG` the endpoint stays disabled (401). Read the token with
  `gcloud secrets versions access latest --secret router0-mcp-token` and give it to Zer0.
  MCP results link to the dashboard: the gateway gets `ROUTER0_PUBLIC_URL` from the optional repo variable
  of the same name (the dashboard's domain, also used for `NEXTAUTH_URL`; the old repo variable
  `ROUTER0_DASHBOARD_URL` is read as a fallback for one release); unset = `https://router0.smalltech.in`.
  The deploy also sets `ROUTER0_VERSION` (the short commit), which `GET /health` reports; the smoke test waits
  for `/health` to answer `"status":"ok"` with this commit's version.
  The gateway's public URL is `ROUTER0_GATEWAY_URL` (unset = `https://api.router0.smalltech.in`). Both services are
  deployed with `--no-default-url`: there is no `run.app` URL, only the domains.

- **Zer0 identity (required).** "Sign in with Google" via Zer0 is the only dashboard sign-in (no
  email/password login, registration or invites), and every `/mcp` tool call needs a valid `X-Zer0-Identity`.
  The gateway refuses to start without the Zer0 settings, and the deploy fails early without the repo variables.
  1. Register router0 at Zer0 as OIDC client `router0` with redirect URI
     `<dashboard URL>/auth/zer0/callback`: the `ROUTER0_PUBLIC_URL` repo variable plus that path
     (default `https://router0.smalltech.in/auth/zer0/callback`).
  2. Store the client secret Zer0 issues as Secret Manager secret `router0-zer0-client-secret` (mounted as
     `ROUTER0_ZER0_CLIENT_SECRET`): the bootstrap does it with `ZER0_CLIENT_SECRET=...`, or
     `printf %s "$SECRET" | gcloud secrets create router0-zer0-client-secret --data-file=-` and grant the runtime SA
     `roles/secretmanager.secretAccessor` on it.
  3. Repo variables (non-secret, set by the bootstrap): `ROUTER0_ZER0_ISSUER` (Zer0's public URL),
     `ROUTER0_ZER0_CLIENT_ID` (default `router0`), `ROUTER0_ZER0_TENANT_ORGS` (`smalltech=<org uuid>`; the org must
     exist, and for MCP it must map to `ROUTER0_MCP_ORG`).
  People get access through their router0 role in Zer0. Everyone signing in through a Zer0 tenant lands in that
  tenant's org (`orgs.zer0_tenant`; smalltech's is the org `05413042-…`, named smallTech), moved there from any
  other org they were in, with the org role from Zer0 (admin: owner, editor: admin, viewer: member).

## First login

On a fresh database, the tenant's org is created at its first sign-in. MCP calls need it mapped to
`ROUTER0_MCP_ORG`: create it first (`INSERT INTO orgs (name, zer0_tenant) VALUES ('smallTech', 'smalltech')
RETURNING id;`) and use that id in `ROUTER0_ZER0_TENANT_ORGS` and `ROUTER0_MCP_ORG`. Sign in to the dashboard with Google. Platform admin
(the Admin page) is `users.role = 'admin'`; after someone's first sign-in, grant it
with `UPDATE users SET role = 'admin' WHERE email = '<email>';`. Existing users and
admins are kept and linked by verified email on their first Google sign-in. Then
add provider keys (Provider Keys page), create a
service token (Tokens page), and use it as the API key with base URL
`<gateway-url>/v1`.
