---
title: "Credential proxy"
description: "Keep provider credentials on the proxy; connect clients with revocable tokens."
weight: 45
---

`term-llm serve proxy` forwards HTTP/SSE and opt-in WebSockets to fixed upstreams,
substituting server-held credentials. It runs independently of chat and provider
configuration. Saving routes does not probe vendors. Each client has its own token and
provider approvals; admin sessions never authorize forwarding.

## Quick start: local passkey administration

```sh
term-llm serve proxy
```

1. Open **http://localhost:8082** on the same computer. Use `localhost`, not an IP:
   passkeys bind to the hostname.
2. Run the printed `cat` command, paste the bootstrap token, name your passkey and
   enroll. The token expires ten minutes after startup; restart if it expires.
3. Open **Providers → Add provider** and choose a preset. The preset asks for only
   what it needs: sign in for ChatGPT or [Grok](#share-a-grok-subscription), [sign in once for Claude Code](#set-up-a-shared-claude-subscription),
   [sign in once for personal Antigravity](#run-personal-antigravity-through-the-proxy),
   or add an API key for a service like Venice.
4. Select the new provider in the **Providers** list. On its **Access** tab,
   choose **New client** (or tick existing clients and choose **Approve selected**).
   That gives an app or device access to every route the provider currently has. For Claude Code and Antigravity, use the
   device launcher instead, after the shared subscription is ready. Save the
   shown-once client token privately. In an app that accepts a custom API root,
   use the route URL and the client token, **not** the upstream credential. The **Clients** tab lets you see and manage
   which providers a client is approved for.

The listener defaults to `127.0.0.1:8082`. Keep its state directory across restarts.
Remote administration requires a stable HTTPS hostname and explicit enrollment.

## Providers and client approvals

A provider is a stored entry with a unique name, a display label, and one or
more routes. Use the exact name, not the label or family, in `proxy.providers`.
The admin UI also names providers by this name (client lists, approval
checkboxes and usage); the label is only a description shown beside it, because
several providers can share a preset's default label, such as `anthropic` and
`anthropic-work` both labelled **Anthropic**. The cost timeline's provider
grouping shows route names, so a multi-route provider such as `chatgpt` can
appear as `chatgpt` and `chatgpt-backend`.
Presets group routes that share a key or account: for example, Exa REST and Exa
MCP are two routes of provider `exa`. Each provider belongs to one family:
**Inference**, **Search**, **Media**, **Embeddings**, **Classification**, **Relay** or
[**MCP**](#connect-a-remote-mcp-server). Remote MCP providers have a dedicated
client URL and approval flow. They are not profiles in `proxy.providers`.
Search, media, Jina and Voyage presets use their canonical provider names.
Inference, classification and
[OpenAI-compatible embeddings](#embeddings-servers) presets can have separately
named providers such as `chatgpt-work` and `jev-work`.

The server computes one status dot across a provider's routes, including subpath
rules. If several conditions apply, the first matching row wins:

| Dot | Reason |
| --- | --- |
| Red | **API key missing** (even on a disabled route), **Sign-in needed** (account not ready or refreshing, or a token-only account has expired), or **Migration needed** (legacy native account), in that order. |
| Grey | **Disabled** — all routes are disabled. |
| Red | The upstream rejected the credentials. |
| Orange | **Refreshing sign-in**, **Unencrypted upstream** (an enabled route uses HTTP to a public address or name), or **Partly disabled**, in that order. |
| Orange | A temporary upstream problem, such as repeated server errors or rate limiting. |
| Green | A client request completed successfully or a manual test passed in the last 24 hours. |
| Grey | No recent success for the current connection. This is not a failure. |

HTTP to a local upstream is not flagged. Local means a loopback, private,
link-local or `100.64.0.0/10` (Tailscale) address, a name without a dot, or a
name ending in `.localhost`, `.local`, `.lan`, `.internal`, `.home.arpa` or
`.ts.net`. The proxy does not look up other names, so use the IP address if a
public-looking name points to a private host. These routes still need
**Allow insecure HTTP upstream**.

The proxy learns from traffic rather than polling upstreams. Refresh the page
state to see new activity. A successful request is evidence for the route used,
not a guarantee that every operation or client works. A change to credentials
or destination, or renaming the provider, invalidates old evidence; changing
the label does not. On
inference providers, a client `GET` refused with a 4xx other than 429 (such as
a gateway that denies `GET /models`) does not change the dot. Inference requests
decide it.

**Providers** lists every provider by family with its dot, any reason, and how
many clients have access; a filter appears once the list is long. Selecting a
provider opens its tabs: **Access** (approve, create or remove clients),
**Connection** (routes, upstream credentials and accounts), **Client config**
(inference providers' term-llm settings), **Settings** (name, label and
**Delete provider**) and **Test** (upstream checks). The page URL names the
selected provider, so you can reload or bookmark it. Each route's facts say which credential the client sends
and which one the proxy adds upstream.

To rename a provider, open **Settings**, enter the new name under **Rename provider** and select
**Rename**. Approved clients keep their access, and the provider's credential,
client settings, default slots and price cards carry over. Routes named after
the provider are renamed with it, but their local prefixes stay the same, so
existing URLs keep working.

After a rename:

- update any client that selects the provider by name, for example in
  `proxy.providers`, `proxy.direct` or `embed.provider`. Running term-llm
  clients see the new name after a restart;
- open WebSocket connections through the provider are closed, and clients must
  reconnect;
- requests and spending already recorded stay under the old name; and
- for an embeddings server, run `term-llm memory mine` on its clients.
  Stored vectors are tied to the provider name.

Search and media providers, Jina and Voyage AI keep their built-in names. With
the operator secret, automation can send
`{"revision": 12, "name": "new-name"}` to `PUT /_proxy/api/providers/<name>`.
If operator YAML manages the proxy, edit the file instead; clients then need
approval for the new route name.

Approving a client for a provider authorizes all of that provider's current
routes, not other providers or future routes. If you add a route, the client
is marked as needing approval for it.

Whether editing a route requires reapproval depends on how you make the change:

- **Browser and admin API:** Edits, including YAML imports, keep existing
  approvals. Changing the upstream, account, access policy, credential rules or
  a relay's credential exchange does not revoke access. Only deleting the route,
  or turning a relay into another kind of route or back, removes its approvals.
- **File-managed (`--config`):** Reloading the file drops approvals for routes
  whose authority changes, for example when you change the upstream base URL,
  account, access policy or credential rules.

Approved clients use whatever the edited route points at. If you replace a
credential with one for a different account, they act as that account from then
on. Remove their approval first if you don't want that.

Existing clients created with per-route grants keep exactly the grants they
already have; they are not expanded automatically. Approve the provider when you
want those clients to cover all of its current routes. Removing approval removes
the client's grants for the provider's current routes; its token and approvals
for other providers stay unchanged.

Grouping never widens access and does not change routing. An **OpenAI API**
provider keeps its own API key and approval even when it targets
`api.openai.com` like the ChatGPT OAuth embeddings route. Existing `?tab=routes`
bookmarks still open **Providers**. The public management API is route-based.

## Share a ChatGPT subscription

1. Choose **Providers → Add provider → ChatGPT**, then **Sign in to ChatGPT**.
2. Open the OpenAI sign-in page from the proxy, enter the one-time code and
   approve the request. Return to the proxy. It stores one login and creates the
   ChatGPT routes together when their names and prefixes are available. No local
   OAuth credential file is required. Your OpenAI account must allow device-code
   sign-in.
3. Select **chatgpt** in the **Providers** list and use its **Access** tab to
   authorize an app or device for the provider's current routes. A successful provider
   sign-in does not give any new client access by itself.

If your workspace disables device-code sign-in, **Advanced** in ChatGPT setup
lets you import credentials manually, even on a new proxy.

Use **Reconnect ChatGPT** on the provider's **Connection** tab to renew the login without changing client
approvals. Use a distinct name when setting up a separate ChatGPT account. The
main route is enough for chat; the other routes cover usage, dictation,
embeddings, and realtime sideband, and one approval covers all of them. If a
route is added later, approve the provider again for clients that need it. A
ChatGPT subscription is separate from the **OpenAI API** key preset. To route
only ChatGPT through the proxy in term-llm, [configure the client allowlist](#using-term-llm-as-a-client)
with `providers: [chatgpt]`.

## Share a Grok subscription

1. Choose **Providers → Add provider → Grok**, then **Sign in to Grok**.
2. Open the xAI verification page, enter the one-time code and approve the
   request. The proxy stores the login and creates one Grok plan route (`/grok/`
   by default).
3. On the provider's **Access** tab, approve the apps or devices that should use the plan.
   With the proxy URL and client token configured, try `term-llm models --provider grok`.
   If the client has a `proxy.providers` allowlist, include `grok`.

Neither the proxy nor its clients need the Grok Build CLI or a local Grok login.
You don't need to paste tokens. If the proxy already holds a Grok login, you can
choose **Advanced → Use a saved account** instead of signing in again.
`grok-bin` is a separate adapter for running that CLI; new proxy setups don't
create a route for it. Existing `grok-bin` routes and their approvals are
unchanged. Choose **xAI API** instead if you want to use a developer API key.

**Connection → Reconnect Grok** renews the same account, including for file-managed
routes, without changing approvals. If a Grok account was already signed out
before the proxy began retaining its identity, it cannot verify a reconnect.
Create a separately named provider for the account and explicitly approve the
clients that need it. For file-managed routes, have the operator make the change.

## Share a GitHub Copilot subscription

1. Choose **Providers → Add provider → GitHub Copilot**, then **Sign in to
   GitHub Copilot**.
2. Open GitHub from the proxy, enter the one-time code and authorize the
   request. The proxy then checks with GitHub that the account has Copilot
   access and opens a Copilot session. If the account has no Copilot plan,
   sign-in stops and nothing is created; an account that can sign up for
   Copilot Free is told so. Otherwise the proxy stores the login and creates one
   Copilot route (`/copilot/` by default) on the API host GitHub assigns to the
   account's plan: individual (Free and Pro), business or enterprise.
3. The proxy runs a connection test straight away and reports how many models
   the account can use. Approve the apps or devices that should use Copilot on
   the provider's **Access** tab. With the proxy URL and client token
   configured, try `term-llm models --provider copilot`. If the client has a
   `proxy.providers` allowlist, include `copilot`.

Clients don't need a local `term-llm auth login copilot`. The login is pinned to
the GitHub user, so **Connection → Reconnect GitHub Copilot** renews only that
account and keeps client access. To import an existing GitHub token instead,
use **Advanced → Import credentials or use a saved account**. Accounts imported
that way can't be reconnected through sign-in.

## Test a provider's connection

Before creating or editing a provider, use the test button on the form to try
its current settings. The proxy sends a real request using those credentials
but doesn't save the draft or replace a stored key. Fix the URL or key and
retry in place. Only **Create provider** or **Save route** applies the change.

For an existing provider, open the last tab, **Test**. Opening the tab does not
send a request. The available operation depends on the route:

- **Inference** normally lists models without generating a response. A public
  model list proves reachability, not access to a specific model. OpenRouter
  tests the key directly because its catalog is public. Some OpenAI-compatible
  and vLLM gateways deny or omit `GET /models`. If the list is refused (any 4xx
  except 429) or unrecognized, and the provider's client config names a model
  (`model`, else the first `models` or `allowed_models` entry), the test sends
  one non-streaming chat completion asking that model to "Say 1". Any HTTP 200
  counts as connected. This uses a little quota, and route policy must allow
  `POST /chat/completions`.
- **Classification** asks the classifier to route a short message to Billing
  or Technical. **Search** requests one result. You can change the sample.
  These requests may consume credits or quota, as can an embedding test.
- **Voyage and Jina** embed a short sample. **ElevenLabs** lists voices
  without generating audio.
- **Relay and custom routes** can send an allowed GET to a relative path.
  Choose a path that requires authentication if you want to check a key. A
  successful public endpoint only proves that endpoint is reachable.

The proxy enforces the route's policy and reports a short result, not the raw
upstream body. An unexpected reply such as an HTML page is not a successful
model-list check, even with HTTP 200. To verify a client's token and permissions,
make the request from that client and inspect **Requests**.

## Connect a remote MCP server

Use **Providers → Add provider → MCP → Remote MCP server** to share a remote
Streamable HTTP endpoint. Bridge is the OAuth client. It keeps the upstream
credentials and gives each approved application a separate Bridge token.
**All users of that token act as the same upstream account.** Approval includes
all current and future tools, including writes the account permits. Only connect
servers and approve applications you trust. This is not tool-level filtering.

Before starting:

- Use database-managed mode (no `--config`) and a stable public HTTPS
  `--public-url`. [Terminate TLS](#https-termination-and-hostname-routing) at a
  trusted gateway. Preserve the original Host, disable request retries, and
  omit query strings from access logs for `/_proxy/mcp/*/callback`. A gateway
  must let that callback and `/_proxy/mcp/complete` reach Bridge without
  requiring the admin session. Do not inject an admin token on `/mcp/`.
- Stop other writers to the state directory before upgrading. Back up the
  private directory securely, including `proxy.db` and `secret-custody.key` if
  present. Schema 15 is not readable by earlier versions. Restore a pre-upgrade
  backup to roll back. A draft requires exclusive ownership until shutdown.
- The server must publish OAuth protected-resource and issuer metadata, support
  authorization code with PKCE S256, a confidential app (`client_secret_basic`
  or `client_secret_post`), and renewable bearer tokens with an expiry. The
  upstream and metadata endpoints must use public HTTPS on port 443.

1. Enter the exact upstream URL without a query or fragment. Choose an ID and
   label and select **Check and save draft**. This reserves the ID and the
   `/mcp/` namespace without granting access. You can return to the same draft
   later. Check the issuer and both OAuth destinations before entering a secret.
2. Register an app with that authorization server using the **exact redirect
   URL** shown. Save the client ID and secret in Bridge, then **Sign in**. If
   the popup is blocked, continue in the same browser. Return to Bridge to
   review the proposed sign-in and give it a label. The label is not a verified
   identity. Replacing a sign-in clears **every** client approval for that server.
3. Under **Access**, approve the application's existing client or create a
   dedicated client and save the token when it is shown. For term-llm, see
   [automatic discovery](/guides/mcp-servers/#use-a-server-approved-in-bridge).
   For other clients use the **Client config** URL
   (`https://your-bridge.example/mcp/<id>/`) with Streamable HTTP. Paste the
   raw token in a bearer-token field, **or** set a custom `Authorization` header
   to `Bearer ` followed by the token. Do not use both, send the app secret, or
   put credentials in the URL. Revoke and replace a lost client token.
4. **Test** initializes the upstream connection and lists a bounded sample of
   tools only if advertised. It never invokes a tool. A server without tools
   can be healthy. Test the actual application separately. Its bearer token
   can also query `GET /_proxy/client/v1/whoami` for active route assignments.

**Pause** blocks requests but retains approvals. **Disconnect** removes the local
sign-in and approvals; **Delete** also removes the registration. Revoke access
at the issuer separately. If the issuer rejects the app credentials, replace
only the secret for the same app, then select **Check refresh**. If refresh was
interrupted or permissions changed, reconnect and review access again. A changed
issuer, OAuth destination or callback origin requires a new registration; Bridge
does not move credentials automatically. Portable YAML exports omit MCP state;
use merge rather than replacement while any MCP provider or draft exists.

Bridge accepts JSON-RPC POSTs (up to the smaller of `--max-body-bytes` and 8 MiB),
JSON responses, request-scoped SSE and DELETE with an owned session handle.
Handles expire after 30 minutes idle or restart; initialize again on 404.
Standalone GET streams, stream resumption, stdio, legacy HTTP+SSE and clients
that require downstream OAuth are not supported. A 401 means the Bridge token
was missing or invalid; 403 can indicate a missing approval or insufficient
upstream scope. A rejected upstream token returns 503, not a new OAuth challenge.
Bridge does not automatically replay a tool call. Interrupted writes may already
have taken effect. The Requests tab records HTTP outcomes, not arguments or results.

## Relay any HTTPS API

Hold a key for any service. Clients get their own revocable token; the proxy
swaps it for your key on the way to one fixed host, for the requests you allow.
A relay can serve GitHub, Discourse, or a private HTTPS API without a preset.
Relays are not advertised in term-llm provider discovery. Use the service's own
client or make HTTP requests directly to the relay mount.

1. Under **Providers → Add provider → Relay to an HTTPS API**, enter the upstream
   URL, client and upstream token headers and prefixes, upstream secret, fixed
   or per-client headers, and allowed methods and paths.
2. In **Access**, approve a client. Supply every per-client header value; none
   are inherited. Changing a value reapproves that client without rotating its
   token. If you add a per-client header later, approved clients get `401` and
   show **Needs approval** until you set its value for each of them. Their other
   values are kept.
3. Share the displayed base URL, header and one-time token. The proxy supplies
   upstream secrets and managed headers.

**Test → Send GET** sends one request without confirmation or redirects. Use a
relative path (`/t/123`), not a URL or local mount. Select an approved client
for per-client headers; drafts use temporary values.

**Connection → Dry run** previews a client's method and relative path
(`/t/123?sort=date`), decision, matched rule, destination if available and
redacted managed headers without contacting upstream or consuming quota.

### Relay restrictions

- Each relay owns one route to one HTTPS origin with optional base path.
  No upstream queries or fragments, plain HTTP, DNS SRV, WebSocket, subpath
  rules, trusted accounts or term-llm client config.
- Require at least one `allow` rule: `METHOD /prefix` (literal prefix),
  `METHOD =/exact` (exact path) or `METHOD /prefix/*` (safe suffix).
  Unmatched requests, `TRACE`, `CONNECT` and [redirects](#forwarding-behavior) are denied.
- The proxy replaces managed headers and rejects duplicates. Query names cannot
  match managed headers, `api_key` or `access_token` (case-insensitive, `-` equals `_`).
- Relay responses override `Content-Security-Policy: sandbox`,
  `X-Content-Type-Options: nosniff` and `Cache-Control: no-store`. The sandbox
  gives rendered upstream pages an opaque origin, separate from the admin UI.
- Optional `rate_limit_per_minute` (1–100000 per client per route) operates
  in memory independently of upstream quotas. Excess requests return `429`
  with `Retry-After` without forwarding.
- **Requests** shows the redacted path (2 KiB maximum, no query), matched rule
  or denial, and approved per-client header values with recognized secrets
  redacted. UI paths and rules include the mount; exports omit it. Older rows
  retain only the rule, so path filters match that pattern. Relay records show
  HTTP and transfer metadata, not model usage or pricing.

Limit upstream permissions. Minted credentials can outlive proxy access.
Path rules cannot distinguish GraphQL or RPC actions in request bodies.
Following absolute upstream URLs in responses bypasses the proxy.

### Credential exchanges for relays

For short-lived bearer tokens, let the proxy exchange protected credentials.
**Credentials → Exchanges** creates [JWT bearer grants](https://www.rfc-editor.org/rfc/rfc7523#section-2.1),
not JWT client authentication. Google service account and Salesforce templates
prefill **Custom JWT bearer** settings. Import [refresh grants](#oauth-refresh-tokens) separately.

1. Under **Credentials → Secrets**, upload or paste an unencrypted RSA key
   (PKCS#8 or PKCS#1, 2048–8192 bits) as PEM or a top-level JSON string field.
   Structured secrets cannot serve as static headers.
2. Add an exchange. Trust both the HTTPS token endpoint receiving the assertion
   and the single origin receiving its token. Check audience and issuer. Only
   set a subject if required: it can impersonate a user. Specify scope in either
   claims or the request form.
3. **Test exchange** mints and discards a token without testing API permissions.
4. In the relay's **Connection**, select **Use a credential exchange**, restrict
   methods and paths, then approve clients under **Access**.

BigQuery example (replace `my-project`):

```yaml
secrets:
  analytics-sa: {format: json, file: /run/secrets/service-account.json}
exchanges:
  analytics-reader:
    type: oauth2_jwt_bearer
    secret: analytics-sa
    token_url: https://oauth2.googleapis.com/token
    allowed_origin: https://bigquery.googleapis.com
    signing:
      algorithm: RS256
      key_field: private_key
      kid: {field: private_key_id}
    assertion_lifetime_seconds: 300
    claims:
      iss_field: client_email
      aud: https://oauth2.googleapis.com/token
      scope: https://www.googleapis.com/auth/bigquery.readonly
providers:
  bigquery: {family: relay}
routes:
  - name: bigquery
    provider: bigquery
    local_prefix: /bigquery/
    upstream: https://bigquery.googleapis.com/bigquery/v2/projects/my-project
    caller_auth: {header: Authorization, prefix: "Bearer "}
    set_headers:
      Authorization: {exchange: analytics-reader, prefix: "Bearer "}
    allow:
      - POST =/queries
      - GET /queries/*
```

For **Admin → Import configuration → Merge**, store the secret first and
use `stored: analytics-sa` instead of `file`. For PEM omit `key_field` and
`kid`; use literal `iss`. Claims are public. Only `client_email`, `client_id`,
`issuer`, `project_id`, `private_key_id` and `kid` are public metadata fields.

Assertion lifetime (default 300s, maximum 3600s) is independent of token
lifetime. Exchanges cache tokens in memory for at most one hour (five minutes
without expiry). Failed early refresh preserves unexpired tokens. A 401 evicts
without replay; repeated rejections within five seconds pause minting for five
seconds. Dry runs never mint. Payload debugging skips exchange response bodies,
but clients receive them unchanged. Avoid credential-echoing endpoints.

Changing an exchange or its secret in the browser keeps client approvals, even
if the new key belongs to a different identity. A file-managed reload requires
reapproval after a change to signing references, claims, scopes, endpoints or
resolved issuer, but not to assertion lifetime or the same identity's signing
key. Rotation clears cached tokens. Enforce SQL permissions and spending limits
through IAM and project quotas, not relay paths.

### OAuth refresh tokens

Use **non-rotating** grants only. Store JSON under **Credentials → Secrets**
as `reader`. Verify both HTTPS destinations before storing:

```json
{
  "client_id": "example",
  "refresh_token": "replace-me",
  "token_url": "https://login.example.com/token",
  "allowed_origin": "https://api.example.com"
}
```

Add `client_secret` for form-based client authentication. Import this YAML,
then select `reports` in the relay's **Connection**:

```yaml
secrets:
  reader: {format: json, stored: reader}
exchanges:
  reports:
    type: oauth2_refresh_token
    secret: reader
    token_url: https://login.example.com/token
    allowed_origin: https://api.example.com
    scope: reports.read
```

Both destinations must match the JSON exactly. The issuer receives the refresh token;
only the allowed origin receives bearer tokens. `scope` is optional.
Changing credentials or scope requires reapproval only on a file-managed reload.
The proxy ignores `token_uri`.
Omitting both JSON destinations selects [Colab](#google-colab) exclusively.

### Google Colab

**Only approve trusted devices.** Clients can spend compute units and control
all active runtimes. Runtime tokens go directly to clients and can outlive
proxy revocation. Drive credential propagation and SSH aren't supported.

Use [colab.yaml](https://github.com/term-llm/term-llm/blob/main/examples/proxy/colab.yaml).
Point `file` at a private (0600) copy of the authorized-user JSON on the proxy.
Colab CLI 0.7.4 uses `~/.config/colab-cli/token.json`. With 0.8.1, export
from the signed-in machine's keyring to a new private file, transfer securely
and remove the temporary copy:

```sh
(umask 077; set -C; keyring get google-colab-cli oauth_token > colab-token.json)
```

Use the `keyring` executable beside `colab` in its virtual environment
if it's not on `PATH`.

For a UI-managed proxy, store that JSON as `colab-oauth` under
**Credentials → Secrets**, substitute `stored: colab-oauth` for `file`, then **Import
configuration → Merge**. **Usage** shows
account balance, hourly rate and active assignments.

Install `google-colab-cli` 0.7.4 or 0.8.1 on the client. Save its approved
proxy token in a private file. Put native flags after `--`:

```sh
export TERM_LLM_COLAB_PROXY_URL=https://proxy.example.com/colab
export TERM_LLM_COLAB_PROXY_TOKEN_FILE=/run/secrets/colab-client
term-llm proxy run colab usage
term-llm proxy run colab -- new -s demo
term-llm proxy run colab -- exec -s demo -f script.py
term-llm proxy run colab -- stop -s demo
```

### Discourse example

Discourse accepts an `Api-Key` and an `Api-Username`. This operator YAML uses
one fixed username, `relay-bot`, and only allows topic reads under `/t/` and
posting to `/posts.json`. Give the upstream key only the permissions you intend
to delegate.

```yaml
providers:
  forum:
    label: Discourse
    family: relay
routes:
  - name: forum
    provider: forum
    local_prefix: /forum/
    upstream: https://forum.example.com
    enabled: true
    caller_auth: {header: Api-Key}
    set_headers:
      Api-Key: {secret: forum-key}
      Api-Username: {value: relay-bot}
    allow:
      - GET /t/*
      - POST =/posts.json
    rate_limit_per_minute: 30
secrets:
  forum-key:
    file: /run/secrets/forum-key
```

For **Admin → Import configuration → Merge**, store the key under **Credentials → Secrets** first and use
`forum-key: {stored: forum-key}` under `secrets` instead of a file reference.
Clients call `https://proxy.example.com/forum/t/123` with their proxy token in
`Api-Key` (no prefix), not the upstream key.

To use a different Discourse username for each client, replace the route's
`set_headers` block with the following and add `client_values` at the same level
as `set_headers`. Keep the other route fields unchanged:

```yaml
set_headers:
  Api-Key: {secret: forum-key}
client_values: [Api-Username]
```

In **Access**, enter each client's `Api-Username` and approve it. Missing
values never fall back to the former fixed username.

## Run native Claude Code through the proxy

Claude Code can opt in to proxy-held credentials. The launcher never modifies
ordinary `claude`: your regular `~/.claude` settings, credentials, hooks and plugins
are untouched, and a plain `claude` run continues to use its own local login.

### Set up a shared Claude subscription

Claude Code routes use a subscription that you sign in to as the proxy operator.
Clients share its limits, so only approve devices you trust.

1. Choose **Providers → Add provider → Claude Code** and click
   **Create shared route & sign in**.
2. Choose the client to sign in from, usually the one on your own device, or
   name a new client. The proxy does not create a separate launcher client. An
   existing client keeps its token and other approvals, and gets access to the
   new route. Do not choose a worker's client.
3. Copy the **Operator sign-in command** and run it on that device with an
   updated `term-llm`. For an existing client, first set `TERM_LLM_PROXY_TOKEN`
   to that client's token, or replace it in the command with the token or a
   credential reference. Start within 15 minutes and finish the Claude browser
   sign-in. If Claude does not ask you to sign in, run `/login`. The proxy holds
   the subscription credentials; workers do not get them.
4. Use **Refresh** on
   **Providers** after finishing sign-in. Once the shared subscription is ready, select
   the provider and click **Add device** under **Shared subscription** on its **Access** tab.
   Run that command on the worker with an updated `term-llm`. The worker uses the
   proxy’s shared sign-in without opening a browser. Issue a separate launcher
   for each worker so you can remove its access without signing out Claude or
   affecting other workers.
5. If the shared sign-in needs attention, click
   **Sign in to shared subscription** (or **Reconnect**) on the same tab for the same
   route, then choose the client to sign in from. Finish sign-in and refresh **Providers**. **Add device** does not sign
   in or reconnect the subscription, and is unavailable while it is not ready.

Remove a worker’s access with **Remove** in the provider’s **Access** tab, or
revoke its client in **Clients**. Do not use **Delete provider** (on **Settings**)
to remove just one worker: it removes all Claude routes, grants and saved proxy
sign-ins.

### Optional: use the same connection with term-llm

The copied launcher command works without changing any configuration file. For
term-llm's `claude-bin` provider, copy the optional provider YAML shown with it.
For example, using a private token file:

```yaml {title="config.yaml"}
providers:
  claude-bin:
    proxy:
      url: https://proxy.example.test/claude-bin/
      token: file:///run/secrets/claude-proxy-token
```

`url` is the Claude route root supplied with the launcher, not the bare proxy origin.
Set `token` to a credential reference for that client's scoped proxy token, not an
Anthropic credential. This provider-local block redirects only `claude-bin`.
If you also use a [top-level `proxy:` block](#using-term-llm-as-a-client), list
only the other providers there (for example, `providers: [chatgpt, venice]`).
Do not list `claude-bin` in both places.

`term-llm models -p claude-bin` combines the Claude Code picker with the shared
subscription's `/v1/models` catalog, which can differ from what `/model` shows
in a local Claude Code login. If the route has a custom request allowlist,
include `GET =/v1/models` for the full catalog and `GET =/api/claude_cli/bootstrap`
so Claude Code can load its account-specific picker options.

```sh
term-llm proxy run claude
term-llm proxy run claude -- --resume
```

The launcher is opt-in per invocation. Supply both `--url` and `--token` to use a
different route root and scoped token for one run; they do not create a route or
provider approval.
Everything after `--` is passed to native Claude. Prefer a `file://` token reference
over a literal value on the command line.

Only the operator launcher signs in. The proxy intercepts the HTTPS token
exchange on `platform.claude.com` and encrypts the real OAuth tokens. It refreshes
the shared login and gives each client launcher a scoped placeholder, not a
reusable Anthropic credential.

The launcher sets a private, term-owned `CLAUDE_CONFIG_DIR` for the child, so normal
Claude state stays separate. The proxy CA is fetched for that launch and trusted
only through the process's `NODE_EXTRA_CA_CERTS`; it is not installed in the
operating-system trust store, and TLS verification is never disabled. Competing
vendor credentials, cloud auth switches and ambient proxy settings are removed
from the child environment. The launcher sets its own `HTTP_PROXY` and
`HTTPS_PROXY` for Claude and marks routing as host-managed so Claude settings
cannot replace them. The calling shell's proxy settings are unchanged.

The tunnel is not a general web proxy or MITM. Only `api.anthropic.com:443` and
`platform.claude.com:443` are accepted. The public startup checks `GET/HEAD
/api/hello` and `GET/HEAD /v1/oauth/hello` work before Claude sign-in; they still
require a granted proxy client, send no credentials upstream, and check the real
upstream response. Other platform traffic is limited to the fixed token endpoint.
On the API host, the proxy forwards validated API-host paths over the authenticated
native tunnel using the operator’s OAuth session, subject to the shared-session
endpoint restrictions and any route Allow rules. Anthropic still decides OAuth
permissions and response status. Platform token exchange remains limited to the
fixed token endpoint, and the public startup probes stay credentialless and
restricted to their fixed paths. There is no credentialless API pass-through or expansion to other
providers. Loopback and safe existing `NO_PROXY` entries stay direct so local tools
and MCP servers keep working; other HTTPS destinations sent through the proxy are
refused. After an hour, a connection closes once its next response is complete.
An intervening reverse proxy must support HTTP/1.1 CONNECT; otherwise point the
launcher at the credential proxy listener directly. Revoking a client or grant
closes its open tunnels. The worker
loses access, but the shared subscription and other workers stay connected. A
compromised worker can still use its granted route and isolated profile; this
is not an OS sandbox.

`term-llm usage -p claude-bin` uses Claude's native `get_usage` control request
through the same binding and does not fall back to local vendor credentials. The **Billing** selector only
categorizes spending records; it does not change login permissions, provider charges
or limits.

If an older release installed its connector settings into your Claude profile, use
`term-llm proxy disconnect claude` once to undo only the settings that connector
owned. The old connector and its browser-approval flow are retired; the native
launcher does not use them and never edits your Claude settings.

## Run personal Antigravity through the proxy

This setup is for the **Antigravity personal subscription**, not Antigravity
Enterprise and not the Gemini API key preset. Operator sign-in and the standalone
`term-llm proxy run agy` launcher require Linux and `agy 1.5.12` or newer.
On macOS the bound ACP worker requires `agy 1.5.13` or newer and
`/usr/bin/sandbox-exec`; the live custom-agent/MCP combination is not yet
verified there. Use HTTPS for remote proxy URLs; plain HTTP is accepted
only on loopback.

1. Choose **Providers → Add provider → Antigravity**, then
   **Create shared route & sign in**. The route uses the fixed
   personal service `https://daily-cloudcode-pa.googleapis.com`.
2. Choose the client to sign in from, or name a new one, as for Claude Code.
   Run the **Operator sign-in command** on your Linux device with
   an updated `term-llm`, using that client's token. This command ends in
   `-- acp --login`. Follow the prompt within 15 minutes
   to sign in with your personal Google account. If `agy` prints a sign-in link,
   open it in your own browser.
3. Refresh **Providers**
   after signing in. Once the shared subscription is ready, select the provider
   and click **Add device** on its **Access** tab to issue a separate
   launcher for each worker. Run it as shown, without `-- acp --login`. Workers
   use the shared subscription and its limits without signing in to Google.
4. Click **Sign in to shared subscription** or **Reconnect** on the **Access** tab if
   the subscription needs attention. Remove a worker’s provider approval or
   revoke its client token to remove only its access. **Settings → Delete provider**
   removes all Antigravity proxy routes, their grants and saved proxy sign-ins.
   Other providers, request history and your normal Antigravity setup are unchanged.

For term-llm's `agy-bin` provider, enable discovery for that provider with
the global `proxy:` block, not `providers.agy-bin.proxy`. Use the discovery base URL (including a mount
prefix if applicable) and the worker's scoped token, not a Google credential:

```yaml
proxy:
  url: https://proxy.example.test
  token: file:///run/secrets/agy-proxy-token
  providers: [agy-bin]
```

The standalone `proxy run agy --url` instead takes the **scoped route** URL.
After operator enrollment, try `term-llm ask -p agy-bin 'Hello'` on the worker.
`term-llm agy-login` is for personal profiles, not shared subscriptions.

Bound ACP connects directly to the upstream credential proxy; there is no
local request-rewriting proxy. On macOS, file-token storage and a mandatory
sandbox keep the child out of the login Keychain. The sandbox permits
loopback for the MCP bridge and outbound connections to the upstream port on
**any host** (a port rule, not a host allowlist). On Linux you can also run
`term-llm proxy run agy` to start a standalone native worker.

The launcher isolates credentials from normal `agy` use. Google tokens stay in
the proxy vault; client aliases bind to grant, route and account slot. The
[isolated tunnel](#forwarding-behavior) permits only the personal service,
`oauth2.googleapis.com` token exchange and `GET /oauth2/v2/userinfo` on
`www.googleapis.com`.

After network errors or HTTP 408/429/5xx, the proxy retries refresh on demand
with exponential backoff (5 seconds to 2 minutes). Providers shows the failure
and retry time. Rejected grants require operator sign-in.

Before each bound ACP, usage, models or cleanup process starts, the scoped
worker HOME is reseeded with a proxy-issued placeholder, not a real Google
token. This file stays in place for concurrent workers. `term-llm usage -p
agy-bin` runs `agy usage --json` in that same HOME; neither usage nor inference
falls back to the local login. **Shared login is outside the personal ACP
profile’s “designed to comply; not confirmed by Google” statement.**

### Upgrade an existing native route

The proxy’s schema v8 upgrade keeps routes, client tokens, grants, and existing
shared Claude sign-ins. It does not turn any old per-device Claude Code or
Antigravity sign-in into a shared login. For each converted account, open
**Providers → Access → Sign in to shared subscription** for its provider and complete one new operator
sign-in. Refresh **Providers** afterward. The operator sign-in restores access
for existing clients; workers do not need new tokens or a vendor login. New
worker launchers and approvals are unavailable until the shared route is enabled
and ready.

## Provision clients with an admin API key

In **Admin → API keys**, create a named key and save the token when shown.
Send the key as a Bearer token to `/_proxy/manage/v1/` over **loopback or HTTPS
only**. Keep it in a secret store; do not use it from browser code.

A key can create clients for **any** grantable route, including routes added
later. Any active key can list, regrant, revoke or purge API-created clients,
regardless of which key created them. Keys cannot see or change browser-created
clients, modify routes, access secrets, accounts, history, money, debug,
passkeys or native provider setup, authorize forwarding, or sign in to the browser UI.
Revoking a key stops provisioning immediately. Select **also revoke clients
created by this key** to revoke its clients too; otherwise those tokens keep
working under their existing grants.

Browser provider approvals apply only to browser-managed clients. The public
management API remains route-based: create and regrant API-created clients with
explicit route grants. Approving a provider in the browser never widens an
API-created client, and adding a route to a provider never adds it to a client
automatically.

Fetch the route names and current configuration `revision` first:

```sh
api=https://proxy.example.test/_proxy/manage/v1
curl -fsS -H "Authorization: Bearer $TERM_LLM_PROXY_ADMIN_KEY" "$api/routes"
```

Use that revision (replace `7` below) to create the client. Save the returned
`token` privately; give the app that client token, not the admin key.

```sh
curl -fsS -H "Authorization: Bearer $TERM_LLM_PROXY_ADMIN_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"name":"Build worker","grants":["venice"],"revision":7,"external_id":"build/worker-1"}' \
  "$api/clients"
```

For a relay with per-client headers, also send their values, for example
`"client_values": {"forum": {"Api-Username": "alice"}}`. If an administrator
adds a header later, the client's relay moves from `grants` to `pending` and is
blocked until you send the grants again with every value.

To replace grants, `PUT /clients/{id}/grants` with `grants` and the current
`revision`. If the revision is stale (`409`), fetch routes again and check the
intended grants before retrying. To recover from a lost create response, look
up the client by `external_id`; the API cannot recover its token. Revoke the
active client (`revoked: false`) and recreate it with the same `external_id`. A duplicate active
`external_id` returns `409` with `client_id`.

```sh
curl -fsS -G -H "Authorization: Bearer $TERM_LLM_PROXY_ADMIN_KEY" \
  --data-urlencode 'external_id=build/worker-1' "$api/clients"
curl -fsS -X DELETE -H "Authorization: Bearer $TERM_LLM_PROXY_ADMIN_KEY" \
  "$api/clients/$client_id"
```

Use `DELETE /clients/{id}?purge=1` to remove an already revoked client. Purging
leaves request and money history intact.

## Provider presets and client settings

Choose the preset from **Providers → Add provider**. Keep provider sign-in and client
access separate: provider credentials let the proxy call the vendor, while
approving a provider lets a particular app or device call the proxy through each
of that provider's current routes. For a service
that uses an API key, you can select a saved key or add one while setting up the
route. The setup guide disappears after the first recorded request and stays
complete across restarts and history cleanup. Route YAML download and
replacement live under **Admin**, not Providers.

Presets supply editable creation defaults, not vendor guarantees or discovery.
Existing routes do not change when presets change. Inference presets include
API-key services, account integrations for ChatGPT, Grok and Copilot, Bedrock
signing, Ollama and configurable compatible servers. OpenCode Go
uses one consolidated route for Chat/Responses, Messages and Gemini; clients
retain its client/session headers. [Bedrock](#set-up-amazon-bedrock) uses the
regional runtime matching its signing account.

Use the route URL without duplicating the vendor version prefix. Client headers:

| Service | Client credential header |
| --- | --- |
| Most services, subscription accounts | `Authorization: Bearer <token>` |
| Anthropic API, OpenCode Go Messages | `x-api-key` |
| Gemini/Live, OpenCode Go Gemini | `x-goog-api-key` |
| ElevenLabs | `xi-api-key` |
| Flux | `x-key` |

Query-key auth is unsupported. Claude, personal Antigravity and Grok CLI gateway
paths have fixture evidence; Cursor and Vibe remain gated. Version/session headers come
from clients. In a route's edit form, set **Usage measurement** to **Automatic**
(`usage: auto`), beside **Billing**. **Advanced** has WebSocket forwarding
(`websocket: true`).
WebSockets require HTTP/1.1; revocation closes live use. `--request-timeout`
limits their handshake, not the whole connection. With automatic usage measurement,
the proxy closes a Responses WebSocket after that long without a message, or between
responses once it is 45 minutes old. It never cuts off a response that is still
sending; OpenAI does, 60 minutes after connecting. Other WebSockets close after an hour.
For Responses WebSockets, **Requests** gets one row per observed response turn,
usually as soon as the upstream terminal event arrives. A reused connection
can therefore show several rows before it closes. The first saved turn replaces
the connection's handshake row so it does not double-count usage. Turns still
open when the connection closes are recorded as incomplete, with unknown
usage if there were no terminal counters. A connection with no identifiable turn
keeps its connection row. Turn details link to the shared connection capture
when debug recording was enabled. Previously recorded connection totals are
not split retroactively.

Venice routes using the official `https://api.venice.ai/api/v1` root enable
response token accounting by default, including older routes where `usage` was
unset. An explicit `usage: off` still disables it. The term-llm Venice client
requests streaming usage automatically. Other streaming clients must send
`"stream_options": {"include_usage": true}`; the proxy does not rewrite their
request bodies or invent missing counts. Existing unmeasured records cannot be
backfilled from responses that were not retained.

Mistral routes using `https://api.mistral.ai/v1` also enable token observation
when `usage` is unset. Completed chat requests can show a USD estimate from
models.dev when the response reports usage and its model has a matching rate.
`usage: off` still disables observation, and this does not reprice old records.

### Set up Amazon Bedrock

Use **one provider per signing account and region**, not one per model. In
`arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/abc123`,
the part after `bedrock:` is the region: `us-west-2`. The upstream base URL is
`https://bedrock-runtime.us-west-2.amazonaws.com`. Don't append `/model`, an ARN
or an operation. The client adds the model path when it makes a request.

1. Open **Providers → Add provider → Bedrock**. Choose a saved AWS account or
   select **Add AWS keys**. Enter the **AWS region**, **AWS access key ID** and
   **AWS secret access key**. Select **Store account credentials**. The proxy
   fills in the upstream URL from the account's region.
2. Under **Bedrock model mappings**, choose **+ Add model mapping** for each
   profile. Enter a short name (for example `dev-sonnet46`) and paste the
   **full ARN** as the model ID. Use profiles in the selected region. Choose
   the **Default model** and optionally a **Fast model** for smaller tasks.
3. Choose **Create provider**, then approve a client under **Access**. On its
   next discovery, term-llm receives the model names and ARNs, **not the AWS
   keys**. With the provider named `bedrock`, try
   `term-llm ask -p bedrock:dev-sonnet46 'Hello'`.

For an existing provider, edit **Client config → Bedrock model mappings**, or
use **Client config → YAML**. Paste the settings directly, without a
`providers:` wrapper. `model_map` resolves the names; `models` lists them in
pickers. Neither restricts which models the AWS account can invoke.

```yaml
region: us-west-2
model: dev-sonnet46
fast_model: dev-haiku45
models: [dev-sonnet46, dev-haiku45]
model_map:
  dev-sonnet46: arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/abc123
  dev-haiku45: arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/def456
```

For an **OpenAI model**, enter AWS's inference profile ID as the model ID, for
example `global.openai.gpt-6-luna`. AWS rejects application inference profiles
for these models. Clients call them through OpenAI's Responses API, so a route
with its own `allow` list also needs `POST /openai/v1/responses`. Both the proxy
and its clients need a version that supports this.

To report their AWS cost under a
[Bedrock project](https://docs.aws.amazon.com/bedrock/latest/userguide/projects.html),
add `OpenAI-Project` with the project's ID (`proj_…`) under **Client config →
Upstream headers**. The proxy sends it only with OpenAI requests, and clients
can't set or change it. The AWS account needs permission to use that project.
AWS's own pages disagree on whether this endpoint accepts a project other than
the default, so try one request before relying on it.

Keep AWS credentials out of client config. To rotate them, use **Connection →
Replace credentials**. For temporary keys choose **Use credential JSON instead**
and include `access_key_id`, `secret_access_key`, `session_token` and `expires_at`
(Unix seconds). The proxy does not renew temporary AWS credentials automatically.

### Edit client settings

Open **Providers → an inference provider → Client config**. Use the form to
set defaults, expand a model to give it an alias and reasoning efforts, or
search **Advanced settings** for a key such as `responses.prompt_cache.ttl`.
The default effort must be one of that model’s declared efforts. The model list
supplies picker metadata; `allowed_models` separately restricts model selection.

The form and YAML editor share a draft. For example, this provider block makes
`qwen-flash-next` the picker name for `CDCK/MoM` and selects `xhigh` by default:

```yaml
type: vllm
model: CDCK/MoM
models:
  - id: CDCK/MoM
    alias: qwen-flash-next
    reasoning_efforts:
      - none
      - low
      - medium
      - xhigh
    default_reasoning_effort: xhigh
context_window: 300000
max_output_tokens: 30000
vllm_thinking_param: enable_thinking
headers:
  X-Discourse-AI-Site: sam
```

On a Gemini route, `service_tier: flex` or `service_tier: priority` selects a
[Gemini tier](/reference/providers-and-models/#gemini-flex-and-priority) for
clients that don’t set their own.

A preset route’s profile selects the client implementation. For example, an
`openai-compatible` route still uses the OpenAI-compatible client even if it
advertises `type: vllm`. Use the `vllm` profile for vLLM-specific behaviour.
To override just `stall_guard` locally, omit `type` from the local provider
block. An explicit local type must agree with both the profile and any
advertised type.

**Client preview** shows what a compatible client would discover before applying
local settings. It does not contact the model or classifier. The proxy adds
`X-Discourse-AI-Site` to upstream requests but omits it from discovery. Use only
[non-secret headers](#forwarding-behavior) here, not credentials.

**Clean pasted YAML** imports a local provider block and reports fields it
removed. Review the result before saving, including any stall guard settings.
The proxy stores settings, not YAML formatting or comments. Saving does not
change approvals. Restart clients to refresh discovery. With `--config`, edit
`providers.<id>.client` in the operator file instead and reload it.

#### Stall guard for approved clients

The [stall guard](/reference/configuration/#stall-guard) runs on the client. In
**Client config → Stall guard**, start with **Shadow** to log when a model would
be nudged after an unfinished turn. **On** lets the client continue the turn.
Models inherit the provider settings unless you override them. For example,
add `stall_guard: {enabled: true, shadow: true}` beside `type` above, then set
`stall_guard: {shadow: false, threshold: 0.35}` inside a model entry to activate
nudging for just that model.

For text classification, choose a **Client defaults → Classification** route
and grant it to the relevant clients. A grant for inference does not grant
classification. **Shadow sends the same request and reply excerpts as On**;
check [what is shared](/guides/classify/#stall-guard) first. Without an eligible
classifier the client can still recover an empty, non-final stop locally.

Upgrade the proxy and clients for this feature. Older clients still receive the
other settings. Before downgrading a proxy, remove the new `stall_guard` blocks
from its stored configuration and operator files: older model decoders can
reject the configuration at startup.

### OpenCode Go: one key, one provider, one approval

Choose the **OpenCode Go** preset and store one upstream OpenCode Go API key.
The parent route prefix is `/opencode-go/`; approve the OpenCode Go provider once
to cover that route.
All protocols use the same scoped client token, not the upstream key. Configure
term-llm's OpenCode Go native base URL as `https://proxy.example.test/opencode-go`.
Its protocol clients select these three API roots:

| Protocol | Client API root | Fixed upstream API root |
| --- | --- | --- |
| Chat Completions / Responses | `https://proxy.example.test/opencode-go` | `https://opencode.ai/zen/go/v1` |
| Messages | `https://proxy.example.test/opencode-go/messages` | `https://opencode.ai/zen/go` |
| Gemini | `https://proxy.example.test/opencode-go/gemini` | `https://opencode.ai/inference/go/v1` |

The parent rule `/` handles Chat/Responses; `/messages/` and `/gemini/` select
Messages and Gemini respectively. Native clients append their operation paths:
`/chat/completions` or `/responses`, `/v1/messages`, and
`/models/<model>:streamGenerateContent`. Each protocol uses the client credential
header shown above. No body conversion is involved; the OpenCode client/session
headers still come from the client.

Named term-llm providers of type `opencode-go` use their own parent namespace:
for example, `household` uses `/household`, `/household/messages` and
`/household/gemini`. Create and approve that provider explicitly; it does not
borrow the built-in OpenCode Go route or another named provider's subpaths.

**Existing sibling-route installations require explicit migration.** Older
`/opencode-go-messages/` and `/opencode-go-gemini/` routes are not silently moved,
merged or approved by changing presets. Review and explicitly replace the old
setup with the consolidated parent and its three rules, then reapprove the
provider and update client roots; remove obsolete sibling routes/grants.
Clients approved before the migration may cover only some of the provider's
routes, so the provider shows as needing approval until you approve it again.
Editing an existing route's upstream, credentials or rules in the browser keeps
its client approvals; a file-managed reload still drops grants whose route
changed. Global term-llm proxy configuration now registers only the nested roots, so migrate the server and
reapprove before switching those clients. Explicitly manually registered legacy
sibling roots remain compatible when bound to the same client principal; missing
protocol roots fail closed rather than contacting a public vendor endpoint.

### Classification presets

Under **Providers → Add provider → Classification**, select **TypeSafe** (Jev),
**OpenAI Decisions**, or **Cloudflare Clef**. Store the vendor key on
that provider and approve it for the clients that need it. OpenAI Decisions is
approved independently of OpenAI chat and ChatGPT plans, even if you choose to
reuse the OpenAI API key. If your OpenAI key requires organization or project
headers, configure them on the proxy route, not the client.

Set **Provider name** before creating the provider. For example, name a TypeSafe
provider `jev-work` and select it with `term-llm classify models -p jev-work`.
It can coexist with `typesafe`, have its own key and approvals, and serve as
the Classification default. Built-in names are reserved. For the suggested names:

| Proxy provider ID | `term-llm classify -p` | Default scoped requests |
| --- | --- | --- |
| `typesafe` | `typesafe` | `POST /v1/systemone`, `GET /v1/models` |
| `openai-decisions` | `openai` | `POST /decisions` (upstream base includes `/v1`) |
| `cloudflare-clef` | `cloudflare` | `POST /@cf/cloudflare/clef`, `POST /@cf/cloudflare/clef-flash` |

New TypeSafe routes default to **Pay as you go** and **Automatic** usage
measurement. On an existing route to `https://api.typesafe.ai`, change those
settings in place under **Connection → Edit** if they still show **Not
specified** and **Off**. The route's
key and client approvals stay the same. The proxy estimates new System One
requests from the response's model and token counts. Its bundled
[TypeSafe list rate](https://docs.typesafe.ai/models) for `jev-1.13.0`,
`jev-1.14.0` and `jev-1.16.0` is US$0.042 per million input tokens, with free
output. For `jev-1.16.0`, it uses the introductory US$0.021 for requests before
2027-01-01 UTC (verified 2026-12-22). TypeSafe's model API does not publish prices. If the rate changes,
use a Home price card for the route name and exact model ID (empty tier) to
override it for future requests. The proxy does not scrape the docs or reprice
past requests.

To choose the model centrally on a TypeSafe or OpenAI Decisions route, set
**Model** under **Connection → Edit** (`model: jev-1.16.0` on the route in YAML).
The proxy then replaces the model in every classification request, or adds it if
the client omits one. Clients need no change or upgrade, and keep their
approvals. Leave it blank to let each client choose. Bodies must be uncompressed
JSON of at most 16 MiB; the proxy refuses any it cannot edit. Raw payload capture
shows the edited request. Clef names its model in the URL path, so choose it on
the client.

For Clef, enter the full upstream Workers AI run root
(`https://api.cloudflare.com/client/v4/accounts/<account-id>/ai/run`), or an AI
Gateway Workers AI root ending in `/workers-ai`. Fill in the IDs on the proxy;
leave off the model path. The bearer token stored on the proxy must be accepted
by the chosen endpoint.

For a new client configuration, set the proxy URL and token and omit
`proxy.providers` to discover approved classifiers. If you already have a
`proxy.providers` allowlist, keep it and add the exact proxy provider name
(for example, `jev-work`). Classifier grants don't bind chat providers.
To keep a classifier direct, list its proxy ID in `proxy.direct` (for example,
`openai-decisions`, not `openai`). Local timeout and image-format settings still
apply, as does the local model unless the route sets one.

To choose a default centrally, set **Client defaults → Classification** (or
`defaults.classify` in the proxy YAML). This is opt-in and doesn't change the
TypeSafe default just because another classifier is approved. See
[Client defaults](#client-defaults) for precedence.

While a classifier is bound to the proxy, it uses the scoped token instead of
local keys or headers, and `--base-url` cannot override its endpoint. Revocation
blocks access on the proxy immediately. After restart, automatic discovery won't
bind the revoked route, so local credentials may be used if configured. An
explicitly listed classifier with a missing or revoked grant fails closed even
after restart. If you're upgrading a client in automatic mode and want to keep
an already-approved classifier direct, add its proxy ID to `proxy.direct`.

Smoke-test TypeSafe with `term-llm classify models -p typesafe` and a classification
request using synthetic input. OpenAI Decisions and Clef list models locally,
so test them with an actual request, not `classify models`.

For a manual binding, set the classifier's `base_url` to the local route URL
without `/v1` or the model path. Set `api_key` to a reference to the scoped
client token. Adding a preset leaves existing routes and grants unchanged.

### Embeddings servers

Use the **OpenAI-compatible embeddings** preset for TEI, vLLM, LiteLLM or any
other server with an OpenAI-style `/embeddings` endpoint. Choose a provider
name, enter the upstream root without `/embeddings` (`https://` or
[`srv://`](#dns-srv-upstreams)), the model and, if needed, a key. The route
allows only `POST /embeddings`. **Test** embeds a short sample.

To make it work without any client configuration, approve the clients and choose
the provider under **Client defaults → Embeddings** (`defaults: {embed: tei}` in
YAML). Without a default, a client selects it by name:

```yaml
embed:
  provider: tei
```

A local `embed.provider` always wins over the proxy default, so remove it from
clients that should follow the default. The default takes precedence over
picking a provider from local Gemini or OpenAI keys.

The client gets the endpoint and model from discovery and sends its scoped
token. A local `embed.providers.tei.model` overrides the advertised model;
local endpoint, key and headers for that name are ignored while it is bound.

Vectors from different models cannot be compared. After you change the default,
or the model under **Settings**, run `term-llm memory mine` on affected clients
to rebuild their stored vectors. Memory search relies on keyword matches until
then.

If a client has a `proxy.providers` allowlist, add the provider name to it. To
keep a same-named local server direct, list the name in `proxy.direct`. Clients
that predate named embeddings providers do not see them; upgrade those clients.

In YAML, `client` accepts only `model` for these providers:

```yaml
providers:
  tei:
    label: Qwen3 embeddings
    client: {model: Qwen/Qwen3-Embedding-8B}
routes:
  - name: tei
    provider: tei
    profile: openai-embeddings
    local_prefix: /tei/
    upstream: srv://_tei._tcp.example.com/v1
    caller_auth: {header: Authorization, prefix: "Bearer "}
    set_headers:
      Authorization: {secret: tei, prefix: "Bearer "}
    allow: ["POST =/embeddings"]
secrets:
  tei: {stored: tei}
```

### Search and fetch presets

Add one provider and approve its current routes for the client. Exa and Jina each
have two routes that use the same named secret. Jina is listed under
**Embeddings** even though its Reader route serves page fetch. If you add
`jina-reader` to an existing Jina provider, approve it for clients that need it;
existing embedding grants do not cover Reader.

| Provider | Route profile | Upstream | Credential header | Client slot and selector | Preset `allow` |
| --- | --- | --- | --- | --- | --- |
| `exa` | `exa` | `https://api.exa.ai` | `x-api-key` | search: `exa` | `POST /search` |
| `exa` | `exa-mcp` | `https://mcp.exa.ai` | `x-api-key` | search, fetch: `exa_mcp` | `POST /mcp`, `GET /mcp`, `DELETE /mcp` |
| `brave` | `brave` | `https://api.search.brave.com/res/v1` | `X-Subscription-Token` | search: `brave` | `GET /web/search` |
| `tavily` | `tavily` | `https://api.tavily.com` | `Authorization: Bearer` | search: `tavily` | `POST /search` |
| `perplexity` | `perplexity` | `https://api.perplexity.ai` | `Authorization: Bearer` | search: `perplexity` | `POST /search` |
| `parallel` | `parallel` | `https://api.parallel.ai/v1` | `x-api-key` | search: `parallel` | `POST /search` |
| `youcom` | `youcom` | `https://ydc-index.io/v1` | `X-API-Key` | search: `youcom` | `POST /search` |
| `keenable` | `keenable` | `https://api.keenable.ai/v1` | `X-API-Key` | search: `keenable` | `POST /search` |
| `sofya` | `sofya` | `https://sofya.co/v1` | `Authorization: Bearer` | search: `sofya` | `POST =/search` |
| `jina` | `jina` | `https://api.jina.ai/v1` | `Authorization: Bearer` | embed: `jina` | Unrestricted by `allow` |
| `jina` | `jina-reader` | `https://r.jina.ai` | `Authorization: Bearer` | fetch: `jina` | `GET /*` |

For manual clients, use the scoped proxy token in the listed credential header;
the proxy substitutes the vendor key. Term-llm fills in these settings from
discovery, including the `/mcp` suffix on the Exa MCP endpoint. An Exa MCP grant
covers the endpoint, not individual MCP tools. DuckDuckGo is keyless and has no
proxy preset. Legacy Google Custom Search remains direct even in proxy-all mode:
its API key is sent in the request URL rather than an authentication header.

## Trusted accounts

Under **Providers**, select a provider and choose **Connection → Edit → Advanced**;
manual credential JSON is still supported for
`chatgpt`, `grok`, `copilot` and `aws-sigv4`. Use the guided sign-in for new
ChatGPT, Grok and GitHub Copilot plan routes.
Select the account when creating its route. Credentials are write-only. Admin
metadata includes state, mode and expiry, plus the region and runtime URL for
[standard Bedrock accounts](#set-up-amazon-bedrock). Account-managed headers
cannot also have static substitutions. Origins and API paths are restricted to
that integration. Sign-out
clears credentials and closes streams; requests fail closed until credentials are
replaced. Claude Code and personal Antigravity use **Access → Add device**
and **Settings → Delete provider**, not this account editor.
For either shared subscription, use **Sign in to shared subscription** or
**Reconnect** to manage the operator sign-in.

For rotating accounts, move custody to the proxy: do not leave another process
refreshing the same token. Rotation is durably fenced and committed before use.
Uncertain post-connection issuer outcomes can require fresh login rather than
reusing a consumed token. Safe pre-connection failures back off. Inference is never
replayed automatically after a vendor 401. AWS supports static/session signing,
not automatic credential-chain renewal.

Operator-only startup import:

```yaml
accounts:
  home-chat:
    kind: chatgpt
    file: /run/secrets/chatgpt-account.json
```

The private regular file is limited to 128 KiB, read only when that account is absent.
After import the stored account is authoritative; remove the bootstrap file.
A different existing kind rejects startup. The Admin UI cannot introduce files.

## Using term-llm as a client

Use a top-level `proxy:` block in the client's `config.yaml`. Set `url` to the
proxy root, not a provider route URL, and use the scoped client token for the
routes you want to use:

```yaml
proxy:
  url: https://proxy.example.test
  token: file:///run/secrets/proxy-client-token
  tag: laptop
```

To use **only** a remote MCP provider through Bridge while keeping inference
local or direct, add `providers: [mcp:hubspot]` inside `proxy:` (replace `hubspot`
with the provider ID). The `mcp:` prefix selects only that mount and keeps the
configuration valid if it is paused or revoked. Bare IDs also work while
advertised, but can also select a same-named built-in provider and unknown
bare names are rejected. Run `term-llm mcp list` and `term-llm mcp info hubspot`.
Both the client and Bridge must support MCP discovery. With an older Bridge,
use the manual Client config instructions or upgrade it. When `proxy.url` is an
HTTP loopback tunnel to Bridge, term-llm dials the tunnel and presents Bridge's
advertised public Host for MCP requests. The tunnel must preserve this Host.

- `proxy.tag` is an optional label for this client, useful when clients share a
  token. Tagged requests appear as `<client> · <tag>` in the proxy's **By client**
  chart and **Requests** list. Use 1–64 letters, digits, dots (`.`), underscores
  (`_`), or hyphens (`-`), starting with a letter or digit. A tag requires a normal
  `sk-tlp-` client token.
- Omit `proxy.providers` to discover all providers advertised for the client token,
  including granted classifiers. No grant means automatic discovery does not bind
  that classifier. The token still limits which routes the client can use. In this
  mode, some unapproved integrations are unavailable instead of staying direct,
  including local providers such as Ollama. If you already use an allowlist,
  keep it and add new provider IDs. Use `proxy.direct` for exceptions in automatic mode.
  Restart the client to pick up changes to its approved providers.
- When set, `proxy.providers` is an allowlist. A provider name selects its granted routes,
  including companions: `exa` covers Exa REST and MCP; `chatgpt` covers its chat,
  usage, dictation, embeddings and realtime routes. To use only ChatGPT, set
  `providers: [chatgpt]`. For media or embeddings, list the provider name, such
  as `flux` or `jina`. A named inference provider such as `chatgpt-work` does
  not bind global feature settings such as `image.chatgpt.*`.
- Unlisted integrations stay direct. `providers: []` selects nothing in the
  top-level block. With `providers` omitted (**proxy-all** mode), use
  `proxy.direct` to keep named integrations direct. A nonempty `proxy.direct`
  conflicts with any explicit `proxy.providers` list, even an empty one.
- Parent names in `proxy.providers` and `proxy.direct` also cover their built-in
  companions when routes are missing. For example, if you list `exa` and only
  `exa-mcp` is granted, Exa REST stays unavailable instead of going direct.

Selected integrations use the advertised route and scoped proxy token instead
of local vendor keys or custom API roots. Missing routes that must stay proxied
use `/_proxy/client/unavailable/<id>`, which always returns `403` without
forwarding. In proxy-all mode, keyed search, media and embeddings integrations
stay bound even when their routes are missing. The exceptions are backends that
can run without a key: Exa MCP, Jina Reader, You.com and Keenable stay direct
and keyless if not advertised. For Exa MCP, You.com and Keenable, this suppresses
both configured keys and the environment fallback. To keep an integration direct
with your own key, opt it out (for example, `proxy.direct: [exa]`).

In proxy-all mode, `direct: [opencode-go]` keeps the whole OpenCode Go protocol
family direct, including named providers of that type. A named provider's own
exception affects only that provider and all its protocols. OpenCode Go uses
one parent approval with nested `/messages` and `/gemini` API roots. Complete
custom chat `url` mappings fail closed: use a compatible `base_url` or leave
that provider direct.

The canonical Claude route is `/claude-bin/`. With a top-level binding, term-llm
uses the granted route URL from discovery. If your launcher uses a different
token or route URL, use that exact URL and token in `providers.claude-bin.proxy`
instead. If you also have a top-level `proxy` block, give it an explicit
`providers` list that leaves out `claude-bin`. Run
`term-llm proxy run claude` without flags to use the binding already in your config.

### Client defaults

The proxy can set one default **route** per slot: `search`, `fetch`, `image`,
`audio`, `music`, `transcription`, `embed` or `classify`. Use **Client defaults**, or set
`defaults` in the proxy YAML, for example `defaults: {search: exa-mcp, fetch: jina-reader, classify: typesafe}`.
The route's profile must serve that slot. Only `classify` and `embed` accept a
custom provider name. Naming a route distinguishes Exa REST from Exa MCP.

An explicit client selector such as `search.provider` or `search.fetch_provider`
wins. Classification follows the same precedence: command-line `-p`, then local
`classify.default_provider`, then an applicable proxy `defaults.classify` route,
then the existing TypeSafe default. The proxy default applies only if the client
is approved for and binds that classifier. Guardian, live voice, and grep
reranking also use the classifier default when their own
[provider settings](/guides/classify/#through-the-credential-proxy) are unset.
The other operator defaults apply only
if the client is granted and binds those routes. Without an applicable proxy
default, search and fetch use the sole bound selector if there is one; otherwise
they keep the built-in selectors (`exa_mcp` and `jina`, respectively). For example,
with both Exa routes bound, search defaults to Exa MCP; with only Brave bound, it
selects Brave. Media slots keep their built-in selectors unless there is an
applicable operator default. An unavailable route or a direct fallback does not
count as bound for this choice. Without an `embed` default, clients keep their
usual [embedding provider choice](#embeddings-servers). Inference providers are
selected by name, not by a slot default.

### Client discovery

Term-llm loads granted, enabled routes and applicable default routes from
`GET /_proxy/client/v2/providers` using the client token. The response groups
routes under provider IDs and includes each route's local prefix and profile.
The proxy only advertises routes whose grant still matches their authority.
Discovery is cached for the life of the client process; restart after changing
routes, grants, defaults or the token to pick up the new configuration.
Revocation itself takes effect on the proxy without a client restart.

Discovery clients that send `X-Term-LLM-Proxy-Capabilities: classification`
can also receive the `classification` family. Without that header, v2 omits
classification providers so older clients can still discover their other routes.
Add `classification-default` to receive `defaults.classify` and
`classification-names` to discover custom names. Clients ignore names that
conflict with their own built-ins. Hidden routes cannot supply defaults.
Add `embedding-names` to receive [named embeddings providers](#embeddings-servers)
and `embedding-default` to receive `defaults.embed`.
Add `stall-guard` to receive provider and model [stall guard settings](#stall-guard-for-approved-clients).
Without it the proxy omits both levels, even when a model has other settings.
These capabilities do not grant route access.

Discovery v1 (`/_proxy/client/v1/providers`) returns `410 Gone`. If v2 returns a
status other than `200 OK`, the client checks v1: a v1 `200 OK` identifies an
older proxy and prompts you to upgrade it. A discovery failure stops
configuration loading; it never switches the client to direct access.

## DNS SRV discovery

Use a `srv://` URL in client configuration to discover the proxy’s HTTPS host
and port through DNS. For example, set `proxy.url` to
`srv://_term-llm-proxy._tcp.example.test`. If the proxy is mounted under `/team`,
use `srv://_term-llm-proxy._tcp.example.test/team`; term-llm appends each
integration’s route beneath that prefix.

For `providers.<name>.proxy.url` or `term-llm proxy run claude` / `agy` with
`--url`, include the full scoped route path, for example
`srv://_term-llm-proxy._tcp.example.test/team/claude-bin`.

Use a DNS zone you trust. Term-llm connects over HTTPS to the first result in
the resolver’s priority/weight order, and the certificate must be valid for
that target hostname. If discovery fails, the connection fails without falling
back to a vendor endpoint. The server’s `--public-url` still takes a concrete
browser origin, not an SRV URL.

## Usage and spending

The **Usage** tab shows limits reported by your configured providers. It reads
subscription usage from Antigravity, Claude,
ChatGPT, Grok, and OpenCode Go, and can show an OpenRouter key's spending limit.
It uses the proxy's configured account or key, not a local CLI login. Each
reported window gets its own row, grouped by provider and model group. For
example, Antigravity's Gemini and Claude/GPT groups
can have separate short and weekly limits. A window's duration comes from the
provider; it need not be five hours.

The bar shows quota **used**; the tick shows **even pace** (the fraction of the
window elapsed when usage was sampled). If you have used 75% with only 60% of
the week elapsed, the forecast says **Runs out 1d 10h early**. Forecasts assume
your average usage rate continues. A missing forecast is not a promise that the
quota will last. See **Resets in** for the reset countdown.

The proxy refreshes these limits in the background every **15 minutes**, even
with the tab closed. Change the interval to **10–1,440 minutes** or refresh
manually. These checks don't invoke a model. If a provider has several bound
accounts or keys, each is refreshed separately: a failure marks only that
binding's last reading stale. The proxy may refresh an expiring OAuth token
even when no inference is running. A quota endpoint denying access does not
invalidate the token used for inference.

Unlike **Usage**, **Home** measures activity that passed through this proxy,
not the upstream account's allowance.

Home opens on **30 days of cost by model**. Choose **Cost** or **Tokens**, a range
(**Today**, **7d**, **30d**), and a split (total, client, provider, or model).
The breakdown lists the biggest contributors first, ranked by cost in the selected
currency or by token count, not by request count. Expand **more** to see the rest
by name. Every breakdown row is clickable: select a **client** or **provider** to
see its models, select a **model** to isolate its usage, or select **Total** to
switch to the model breakdown. The **Viewing** breadcrumb shows the active
filters. Use **×** to remove the last filter, or choose an earlier breadcrumb to
go back. Changing the metric, time range, or split keeps the active filters.

**Tokens** also splits usage into input, output, cache reads, and cache writes
for the range and each group. Hover over a bar to see its biggest contributors,
or [click it](#explain-a-bar) to see what they paid for. Currencies remain separate.

Home starts in your browser’s timezone. Under the chart, click **UTC** beside
**Times in** or click your local timezone to switch back. **Today** starts at
midnight in the selected timezone. Longer ranges and the **Custom** calendar
use the same day boundaries, so totals can change. If your browser already
uses UTC, there’s nothing to switch.

The address bar reflects the metric, range, split, currency and UTC selection.
Reload or bookmark that URL to restore those preferences; opening bare
`/_proxy/` restores this browser’s last selection. Drill-down filters apply only
while the Home view is open; client, provider, and model identities are not saved
in the URL or in browser storage. **Reset view** clears the filters and restores
the default chart without changing your timezone.

Only traffic through this proxy is counted. Missing evidence is not zero.
Provider token semantics are normalized without counting caches/reasoning twice;
legacy token history is recoverable only while original evidence remains.
The chart timezone does not change plan summaries, monthly alerts or provider
spending-limit resets. Those use the **Billing timezone** under **Money
settings**. Monthly alerts warn; they never stop requests.

Pricing uses the shared **models.dev** catalog, with exact provider/model matches
and published context tiers. Explicit operator rate cards override the catalog;
bundled first-party prices are an offline fallback. The proxy loads its snapshot
from `<state-dir>/pricing`, refreshes in the background (12-hour catalog TTL), and
keeps the last good snapshot if refresh fails. Request handling never fetches
prices. When a new model shows no cost, use **Admin → Model prices → Refresh
prices** (or `POST /_proxy/api/pricing/refresh`) to fetch the catalog now;
finished requests are not repriced. `TERM_LLM_OFFLINE` disables both kinds of
refresh. Price details show the source and retrieval date. Missing rates/counts
stay unknown; no fuzzy matching, automatic FX or invented invoice charges.

For account-backed **AWS Bedrock** routes on regional `bedrock-runtime` endpoints,
the proxy looks up the exact model ID returned in the response under
`amazon-bedrock`. It never prices the client alias or the requested application
inference profile ARN. An unprefixed model ID uses its own catalog entry: the
AWS region alone does not identify a global or regional routing profile. If the
profile's actual rate differs, set an operator rate card for the returned ID.

Anthropic charges more to cache a prompt for one hour than for five minutes.
When a response reports how its cache writes split between the two, each part is
priced at its own published rate. If models.dev has no one-hour price for the
model, the cost is shown as **At least**, with those writes at the default rate.
If the response reports only a total, all of it uses the default rate and Price
details says so. In your own price cards, set the optional
`cache_write_1h_micros_per_million`; without it, `cache_write_micros_per_million`
covers every write.

For account-backed ChatGPT plans, the API-equivalent estimate uses the exact
response model and the service tier requested by the client. The ChatGPT
backend can report `default` even on Fast (`priority` or `fast`) and Ultrafast
requests. On the public OpenAI API, the proxy uses the tier reported in the
response instead, so a Fast request processed as Standard gets Standard rates.
OpenAI speed estimates use dated rates for the exact model and context length;
GPT‑6.2 Ultrafast switches from promotional to list rates on March 1, 2027
(Pacific time), based on when the request started. If the requested tier cannot
be determined or a matching tariff is unavailable, the ChatGPT comparison
stays unpriced. If a cache-write premium cannot be fully measured, a speed
estimate may be shown as a lower bound.

Gemini API requests are priced by the tier Google reports in the response, so a
Priority request that Google downgraded gets Standard rates. Flex and Priority
use dated rates from [Google's price list](https://ai.google.dev/gemini-api/docs/pricing),
because models.dev only lists Standard ones. If Google doesn't report the tier,
a Flex request still gets Flex rates, but a Priority request is shown as **At
least** its Standard cost. Google will charge for cache writes on Gemini 4 models
from January 12, 2027, without reporting how many there were. Flex and Priority
estimates for those models are lower bounds from then on. In your own price
cards, an empty tier covers Standard; add cards for `flex` and `priority`.

For account-backed Grok plans, a standard versioned Build response such as
`grok-4.7-build` can use the matching public API model (`xai/grok-4.7`) for its
API-equivalent estimate. Fast variants require their own published rates; they
never inherit standard pricing. The estimate preserves the reported model and
does not change plan billing or reprice historical requests.

For Venice chat completions, the proxy reads top-level `cost` or `usage.cost`
from the response, including the final usage chunk of a stream. It adds `usd`
and `diem` at **1 DIEM = US$1**, ignores `diam`, and rounds the sum once to the
nearest millionth of a dollar.
For example, `{"usd":0,"diem":0.0002498}` records **US$0.000250**. This is a
provider-reported cost, not a token-price estimate. Raw payload capture is not
required, and previously recorded requests are not repriced.

For routes using `https://api.exa.ai`, observation is enabled automatically
when `usage` is unset, including on existing routes. No new key, client grant,
or price entry is needed. On pay-as-you-go routes, the proxy records
`costDollars.total` from completed `POST /search` JSON responses as a USD
estimate, not a confirmed charge. Missing or invalid amounts, streamed search
responses, and previously recorded requests aren’t priced by this integration.
Set `usage: off` to disable observation.

For Gemini Developer API routes, enable `usage: auto` to observe synchronous
`POST /interactions` JSON requests. On pay-as-you-go routes to Google's official
API, a completed Lyria response with an exact priced model and one inline audio
output gets a dated **per-song estimate**, not a reported charge. The proxy never
uses Interactions token counts to infer a price. Incomplete, ambiguous and
unsupported responses get no estimate; old requests are not repriced.

Subscription activity is valued at the API rate when a stored **API-equivalent
estimate** is available. The Home Cost graph includes these estimates; click a
bar to see which models they belong to. They do not count as actual spending
or budget usage. Unsupported service
tiers remain unpriced. Expand **Plan estimates at API rates** on Home for today
and month-to-date totals, coverage, and **Price details**.
Historic estimates keep their original price; old unpriced history is not
automatically repriced. Subscription fees and savings are not inferred; estimates
exclude taxes, discounts, credits and fees.

On **Home**, choose **Custom** beside Today, 7d and 30d to compare up to 400
calendar days in the chart timezone. Use the quick picks, click or drag between two days,
Shift-click to extend a range, or click a month name to select that month.
Use arrow keys to move within the calendar and Enter or Space to select dates.
You can also type `YYYY-MM-DD`, `Nov 3`, or `3 Nov` (numeric slash dates are
ambiguous and not accepted). The calendar's spend bars and preview use the
selected currency and active client, provider and model filters. The chart shows
hours for one day, days for 2–62 days, and Monday-start weeks for longer
ranges. Today is in progress; earlier end dates include the full day.

The timeline endpoint accepts `range=custom&from=YYYY-MM-DD&to=YYYY-MM-DD`
with an optional `timezone` and `grain=day`. Dates are inclusive, cannot end in
the future, and must span at most 400 days. The endpoint does not clamp API
queries to retained history; the calendar limits selection to available dates and
the latest 400 local days. Responses include `grain`, `history_start` (the first
retained timestamp, or `null`), and the requested `from` and `to` for custom
ranges. The custom prior window covers the same number of local dates immediately
before `from` and is omitted without covering history.

### Shared provider spending limits

Open **Providers → Access** and set a daily or monthly USD limit. For example,
with **$10 per day** on OpenAI, if two clients spend $6 and $4, the proxy
rejects the next request from **either** client with **HTTP 429** and a
`Retry-After` header. The limit covers all routes of that provider. Other
providers keep working. The monthly alert on Home still only warns.

The proxy counts recorded pay-as-you-go USD charges and estimates (including
lower bounds), not subscription equivalents or calls made outside the proxy.
It checks the total in memory before forwarding. **It does not reserve funds**:
a request that takes the total over the limit finishes normally, as do other
requests already in flight. Several concurrent requests can overshoot by more
than one request's cost. A failed or interrupted request may still cost money
upstream even if the proxy never receives usage for it.

Spending follows the request's **start time** in `money.timezone` (UTC by
default). A day resets at local midnight and a month on the first. Changing
the limit or restarting the proxy counts earlier spending in the same period.
The per-client amounts explain the total; they are not separate allowances.

A completed billable call with no usable USD price pauses new requests with
**HTTP 503** rather than counting as free. Check the price and usage settings.
Adding a price does not reprice past requests: wait for the reset or remove the
limit to resume. The proxy also pauses if it cannot verify the spending total.
If history was temporarily unavailable, save the limit again to retry.

Enabling a limit or changing its period or billing timezone rebuilds the total.
While that happens, only the affected providers pause new requests. Changing
just the amount normally reuses the current total.

While a limit is active, the proxy rejects known unmetered operations such as
embeddings, image generation, audio transcription and unmetered live sockets
with **HTTP 503** before forwarding them. That refusal does not pause other
requests. WebSockets require metered Responses turns.

Limits are available for pay-as-you-go providers with automatic usage tracking.
In operator YAML, add `spend_limit` to the provider, not to a route. Use `day`
or `month` and a positive integer in millionths of a US dollar. Omit the field
for no limit. For example, on an existing provider:

```yaml
providers:
  openai:
    label: OpenAI
    spend_limit: {period: day, limit_micros: 10000000}
```

### Explain a bar

Click a bar on **Home**, or focus it and press Enter, to see what happened in that
hour, day, or week. Step to its neighbours with **‹** and **›**. When the chart is
split by client or provider, the panel also lists the amount for each. It opens on
the tab you used last, even after a reload.

**Explain** covers one model at a time. Choose another under **Showing**.

- **Where the money went** itemizes 5-minute and 1-hour cache writes, cache reads,
  output, and input at the prices stored with each request. Amounts charged per
  request have no such split and get a row of their own. **≥** marks a cost that
  leaves out requests without a price.
- **How well the cache worked** shows the share of input read from cache, and any
  *rewrites*: context that a conversation had already cached but had to send
  again. Anthropic models pay for it as a cache write, others as ordinary input.
  Rewrites are grouped by the time since the conversation last used its cache,
  which separates caches that expired from those that should still have been there.
  **Added cost** is what sending that context cost beyond reading it from cache.
- The chart below shows when the money was spent. The figures under it cover tool
  calls, context size, and speed.

**Trace** draws each conversation, costliest first, with one bar per completion.
The taller the bar, the larger the context: pale purple was read from cache, light
orange is new, and dark orange was sent again. A thin line marks a gap of more
than five minutes. Select a conversation to list its costliest completions.

The proxy doesn't store conversation IDs. It infers conversations from how
completions reuse each other's cache, how their size grows, and which WebSocket
connection they share, so conversation and rewrite counts are estimates.

Only the Anthropic Messages and Bedrock protocols report cache writes. For other
providers, such as ChatGPT and Gemini, a rewrite is a follow-up that reads back
less from cache than its conversation had already sent. A new conversation also
reads little or nothing, but isn't a rewrite. Models that never report reading
from a cache can't be traced.

Tracing needs request records, which are kept for 30 days by default. **Explain**
itemizes the cost without them.

The `timeline/interval` endpoint returns the same details for one bucket of a
timeline response. Pass the bucket's `start` and `end` unchanged, along with the
response's `grain`, a `currency`, and the same client, provider, and model
filters. Intervals with more than 160,000 requests return 422.

### Request ledger

The request ledger shows model, client, normalized total input/output, cache-read
share, duration and price. If neither a served nor requested model is observed,
the row shows the method and path. If token usage is unavailable, it shows bytes in and out when recorded.
Byte sizes are abbreviated; hover for exact counts. Dates and times use the
browser timezone. Expand a row for reported counters, requested settings and
response facts.
Missing values are not zero. Total input includes
cached tokens exactly once across provider conventions. Repeated unmeasured HTTP
errors collapse within each page; expand ×N to inspect individual requests.
Measurement requires `usage: auto` and supported response evidence; arbitrary
protocols and responses without usage cannot supply exact counts.

In **Requests**, edit the fields under **Filters**, then choose **Apply filters**.
**Provider** covers all the routes a provider has now; if there are several, a
**Route** field appears so you can pick one.
The count beside **Filters** describes the results on screen, not pending edits.
**Refresh** reloads the current page with the applied filters; **Clear** returns
to the first page of all requests. Visible Requests page 1 checks for changes
once a second using the applied filters. Unchanged results stay in place, and
changes wait while you inspect a request. Older pages and hidden tabs do not poll.
JSON export uses the applied query and includes
up to 1,000 matching metadata records, never bodies, query strings, arbitrary
headers or secret values. For relays, this includes the redacted path, matched
rule, and redacted per-client header values applied by the proxy. Admission
commits before dispatch; incomplete outcomes remain unknown. Requests default
to 30-day retention; financial history is separate.
Path redaction cannot detect arbitrary secrets: avoid sensitive path identifiers.

### Request insights

On routes with `usage: auto`, **Requests** shows a positive thinking-token subline
and requested effort when observed. Open a request to see **Requested** settings
(model, thinking/budget, output cap, sampling and supported tool/cache controls),
**Response** facts (served model/tier, finite finish reasons and usage), and the
request metadata. These sections are immediately visible; raw payload capture
retains its separate explicit access controls. The Gemini Interactions summary
shows interaction status, output block counts, and inline audio MIME type and
encoded size when observed. It omits the audio, lyrics and error message text,
and is available even when raw capture is off.

Request settings are passively extracted only from recognized HTTP JSON inference
bodies within a 1 MiB/depth-64 budget, without extra provider calls or tokenization.
Unsupported/encoded/oversized/partial bodies and old history are not evidence of
provider defaults. Zero and false remain explicit values. Settings never replace
the served model. Only the service tier can affect a price: for ChatGPT plan
estimates, and for Gemini responses that don't report theirs. A conflicting
observed model or service tier can also rule out a Lyria estimate. Metadata
history/export includes no new prompts, bodies, tool names/schemas, cache keys, or
upstream identifiers.

Thinking is included in OpenAI output counts, but additional to Gemini candidate
output. Cache-write TTL subcounts are part of their parent, not added to it. Unknown counts
are not zero, partial counts remain lower bounds, and **First byte** is not TTFT.
WebSocket request-setting correlation and token-rate measurements are not supported.

## Configuration

A plain-text secret is a name and a value, not bound to an upstream origin. Routes can
reference it by name, including from different hosts. Referenced secrets cannot
be deleted. Values are write-only in the admin UI, but anyone who can edit routes
can send any available key to an upstream they choose. Restrict route editing to
trusted administrators. Client grants still pin the upstream origin and base
path and the secret name; clients cannot redirect the key.

### Importing YAML without losing providers

To add a provider, open **Admin → Import configuration**, leave **Merge**
selected and choose a file or **Paste YAML** (up to 1 MiB). Click **Preview
import**. The server validates the combined configuration without saving it.
Check the names under **Added**, the upstream origins and credential references,
then click **Apply merge**. Approve clients
for the new routes separately.

- **Merge** keeps omitted providers, routes, defaults, exchanges, secret
  references, money settings and request header rules. It adds new names and
  accepts identical entries. Conflicting definitions block the entire merge.
  Once a route exists, Merge cannot introduce or change proxy-wide header rules
  or money settings. Edit those separately. Rename or omit conflicting entries,
  or edit the existing provider directly. Empty `routes: []` never deletes routes in Merge.
- **Replace** is for a complete configuration, not a snippet. It requires a
  `routes` list (`routes: []` removes **all** routes). Review the names being
  removed or changed and the routes that will lose approvals. Routes that keep
  their names retain approvals, even if their upstream changes, unless a relay
  becomes another kind of route or the reverse. Check **Route destinations and
  credentials** carefully;
  the preview hides paths and literal values. Click **Download backup**. Check that your browser saved
  `routes-before-replace.yaml` before typing `REPLACE` and clicking **Apply
  replacement**. If fetching the export fails, replacement stops.

The resulting YAML export must fit the 1 MiB import limit. Replace also checks
that the pre-replacement export fits this limit. A browser can block or cancel a
save without notifying the proxy, so verify the file yourself.

For automation, send `POST /_proxy/api/import` with `revision` from the current
admin state, `yaml` as a string, `mode` (`merge` or `replace`) and `preview: true`.
Review the response. To apply, repeat the same request with the returned `token`
in place of `preview`. For replacement, first save `GET /_proxy/api/export` and
include `confirmation: "REPLACE"` in the apply request. Legacy one-step imports
are rejected. Refresh and preview again if the configuration changed.

If you accidentally removed providers, download the current configuration
first. **Merge** the missing definitions and dependencies from a previous
export, then reapprove the affected clients. YAML contains definitions and
references, not stored secret values, client tokens, grants, passkeys or
history. Removing a reference does not delete its stored credential. There is
no automatic server-side YAML history. Only operator-authored files may
introduce private regular secret files (maximum 16 KiB, trailing newlines removed).

**Admin** exports [request header rules](#removing-incoming-request-headers)
as `strip_request_headers`, including `[]` if none are configured. In **Replace**,
a list replaces the rules and `[]` clears them. Omitting this key keeps current
rules in either mode. Before rolling back, note that
older binaries reject this YAML key. In UI-managed mode they ignore stored
rules immediately and drop them on the next configuration save.

### Operator-managed configuration

With `--config ./proxy.yaml`, routes and header rules are read-only in the UI.
The complete file is authoritative: omitting `strip_request_headers` means no
additional removals. **Reload file** validates and activates changes atomically,
retaining the old configuration on failure. Files are not watched. Example:

```yaml
providers:
  service:
    label: Example Service
    client: {type: openai_compatible}
routes:
  - name: service
    provider: service
    local_prefix: /service/
    upstream: https://api.example.com/v1
    caller_auth: {header: Authorization, prefix: "Bearer "}
    set_headers:
      Authorization: {secret: service-key, prefix: "Bearer "}
    usage: auto
    billing: pay_as_you_go
    redirects: refuse
secrets:
  service-key:
    file: /run/secrets/service-key
```

Every route needs a `provider` matching an entry under `providers`. Include
`profile` for preset routes; a hand-made route can omit it and use `client.type`
for inference. A profiled provider's family comes from its profile; an
unprofiled provider defaults to `inference`.

Enabled defaults true. `stored: <name>` references an existing same-name secret.
HTTP upstreams need explicit `allow_insecure_http: true`. Prefixes must be canonical,
non-overlapping, non-root and end with `/`; admin/asset/health paths are reserved.
There is no interpolation or command execution. Request bodies are forwarded
unchanged unless a classification route sets `model`.

On non-relay routes, omitting `allow` can grant all methods and relative paths under the
upstream base, potentially including management APIs. Use narrow credentials.
Plain entries such as `POST /responses` match by literal path prefix, not by
segment or exact path. Use `POST =/responses` to match only the exact path
relative to the upstream base. Account routes always enforce integration
restrictions.
`redirects` is `passthrough` or `refuse`; WebSockets/usage default off. Billing defaults
unspecified; choices are `pay_as_you_go`, `plan`, `local`, `unspecified`.

Provider approvals are stored per client, not in route YAML. Importing YAML
through the admin UI or API and reloading a `--config` file follow different
[reapproval rules](#providers-and-client-approvals). Deleting a route removes
its grants; recreating it does not restore them. Disabling a route or rotating
a secret in place retains grants. A replacement credential may have broader
vendor privileges: the proxy cannot infer those.

### Catch-all `allow` entries

Use `METHOD /prefix/*` when the path tail is opaque, for example when it contains
an escaped identifier or a URL. The method must be explicit and uppercase
(`CONNECT` is not allowed); `*` is allowed only as the entire final path segment.
`GET /v1/*` matches `/v1/` and paths beneath it, not `/v1`, `/v10/x` or an encoded
slash in place of the literal boundary. `GET /*` covers any safe path for `GET`
only.

Matching uses the escaped path relative to the selected destination. The prefix
must be canonical. The tail can contain doubled slashes, colons and escapes,
but the path must be at most 8 KiB and cannot contain dot segments, backslashes
or control characters, including after decoding. Allowed paths and queries are
forwarded without normalizing the tail. On a subpath route, put `allow` on the
individual rule. Catch-alls are not allowed on account routes. On a file-managed
reload, adding or widening one requires new approval for that route.

### DNS SRV upstreams

A route’s `upstream` (or any subpath rule’s `upstream`) can be a DNS SRV URL,
for example `srv://_inference._tcp.example.com/v1`. The server selects the first
result in the resolver’s priority/weight order and connects to that host and
port over HTTPS, preserving the base path. Use a DNS zone you trust and a TLS
certificate valid for the discovered hostname. For example, if the record
points to `api.example.com` on port `8443`:

```yaml
providers:
  inference:
    label: Inference gateway
    client: {type: openai_compatible}
routes:
  - name: inference
    provider: inference
    local_prefix: /inference/
    upstream: srv://_inference._tcp.example.com/v1
    set_headers:
      Authorization: {secret: inference-key, prefix: "Bearer "}
secrets:
  inference-key:
    file: /run/secrets/inference-key
```

Discovery runs on startup, when saving routes, and on operator file **Reload**,
not on each request or when rotating a secret. Admin YAML imports retain pinned
answers for existing SRV references. If a new reference resolves differently
between preview and apply, preview again. If discovery fails, the new
configuration is rejected and any active routes stay unchanged. The upstream
portion of a client approval uses the exact configured `srv://` string, not
the selected host or port. This also applies to trusted-account routes, which
still enforce the account's permitted upstreams. Use SRV only where you trust
every target published for that record with the route's credential. DNS changes
alone do not move active traffic.

Existing approvals tied to the SRV record carry forward automatically. Only
older approvals tied to a resolved host and port need to be reapproved in
**Clients**. Client tokens do not need to change; static HTTP(S) grants are unaffected.

## Explicit setup and production administration

Passkey administration is default. For controlled enrollment:

```sh
install -d -m 0700 ./proxy-state ./proxy-secrets
(umask 077; openssl rand -hex 32 > ./proxy-secrets/bootstrap)
term-llm serve proxy --state-dir ./proxy-state \
  --public-url http://localhost:8082 \
  --passkey-bootstrap-token-file ./proxy-secrets/bootstrap
```

A bootstrap/recovery secret exchanges once within ten minutes of startup for a
five-minute enrollment grant. Remove explicit flags/files after enrollment;
automatic local bootstrap files are cleaned up. Enrollment is not a machine token
or permanent admin password. Do not reuse secrets on restart.

### Passkeys, sessions and recovery

Keep a spare passkey. Adding/revoking keys or signing out other browsers needs fresh
authentication; the final key cannot be removed. Sessions expire after 12 idle hours
or seven days overall and survive restart via private token hashes. Restart clears
pending ceremonies/grants, not keys or clients. Logout revokes its session.

If keys are lost, restart the same store with a fresh private
`--passkey-recovery-token-file`, choose **Recover access**, enroll and sign in.
Recovery invalidates sessions but retains old keys: explicitly revoke lost keys,
then remove the recovery flag/file. Routes and upstream credentials are unchanged.

### Operator secret: bearer mode, auth gateways and automation

`--admin-token-file <private-file>` provisions one full-admin operator secret
(at least 32 non-whitespace characters; use `openssl rand -hex 32`). It follows
the same bearer pattern as `serve` and Hub:

- `--auth bearer --admin-token-file F` administers without passkeys. The browser
  sign-in form accepts the secret, and every `/_proxy/api/` request may instead
  send exactly one `Authorization: Bearer <secret>` or `X-Api-Key: <secret>`
  header. `--auth token` is an older name for the same mode.
- `--auth passkey --admin-token-file F` keeps passkey sign-in and also accepts
  the header, like Hub's `--auth passkey --token`. The header cannot list,
  add or delete passkeys, or revoke sessions; that still needs a passkey.

Behind an auth gateway (SSO, an access proxy, or a third-party app), let the
gateway authenticate people and inject the header on admin paths only. The UI
then opens without a sign-in screen and hides **Sign out**; sign out at the
gateway. Don't inject it on client routes, `/_proxy/client/` or
`/_proxy/manage/`; those use client tokens and admin API keys. Send exactly one
of the two headers: strip any incoming `Authorization` when injecting
`X-Api-Key` (as below), or strip `X-Api-Key` when injecting `Authorization`.
A request carrying two operator credentials is rejected; other `Authorization`
schemes such as `Basic` are ignored. The bootstrap and recovery secrets must
differ from the operator secret.

```caddyfile
proxy.example.test {
    @admin path / /_proxy /_proxy/ /_proxy/api/* /_proxy/assets/*
    handle @admin {
        forward_auth sso.internal:4180 {
            uri /oauth2/auth
        }
        reverse_proxy 127.0.0.1:8082 {
            header_up -Authorization
            header_up X-Api-Key {env.PROXY_ADMIN_SECRET}
        }
    }
    handle {
        reverse_proxy 127.0.0.1:8082 {
            flush_interval -1
        }
    }
}
```

A header injected by a gateway is sent automatically, like a cookie, so the
browser checks still apply. Browser mutations need the matching `Origin`
and the `X-CSRF-Token` returned by `GET /_proxy/api/auth/status` or
`GET /_proxy/api/state`. Scripts and services that send neither `Origin` nor
`Sec-Fetch-Site` can call the admin API directly:

```sh
curl -fsS -H "X-Api-Key: $(cat ./proxy-secrets/admin)" https://proxy.example.test/_proxy/api/state
```

Unlike [admin API keys](#provision-clients-with-an-admin-api-key), the
operator secret has full administrative access and cannot be revoked from the
UI. Send it only over loopback or HTTPS. Eight invalid header attempts from a
peer within a minute return `429`. Rotate it by replacing the file and
restarting the proxy; browser sessions created with the sign-in form also end
on restart.

### HTTPS termination and hostname routing

The listener has no built-in TLS. Remote deployments require a stable domain,
`--public-url https://proxy.example.test`, explicit enrollment and a trusted external
terminator. Route the whole hostname at its root; preserve Host and paths including
`/_proxy/`, client routes and `/healthz`. Mount paths/IP passkey origins are unsupported.
Keep the backend private; do not trust arbitrary forwarded headers.

```caddyfile
proxy.example.test {
    reverse_proxy 127.0.0.1:8082 {
        flush_interval -1
    }
}
```

Use real DNS/trusted certificates; `.test` is illustrative. Never disable TLS
verification. Preserve streaming/cancellation, allow request timeouts, and do not
add retries. Secure/HttpOnly/SameSite cookies, exact Origin/Host and CSRF protect
administration; network/rate limits still matter. Protect machine traffic with TLS.
If your gateway adds identity or visitor headers, decide [which headers should
stop at the proxy](#removing-incoming-request-headers).

## Forwarding behavior

A provider's client config may list non-secret `headers` (for example
`X-Discourse-AI-Site: sam`). The proxy adds them to every upstream request on
that provider's routes and does not advertise them to clients. Route header
substitutions win on a name clash; credential headers such as `Authorization`
or `x-api-key` must be stored secrets on the route instead.

Headers replace rather than append. Duplicate credentials are rejected. Client
auth, cookies, forwarding/rewrite/proxy and hop-by-hop headers are stripped;
upstream Host is fixed and Set-Cookie removed. Opaque bodies, escaped identifiers
and raw queries pass through. Usage-enabled routes request identity encoding;
unexpected encodings/extensions remain unmeasured. Redirects are never followed.
Routes in `refuse` mode (including all relays) return `502` for upstream `301`,
`302`, `303`, `307` and `308`. `304 Not Modified` passes through, including in
`refuse` mode.
Traversal, controls, absolute targets, CONNECT and unsupported upgrades are refused
by ordinary forwarding. The constrained Claude Code and personal Antigravity
tunnels above are separate CONNECT paths that intercept TLS only for their fixed
provider hosts and require a matching route grant. This is not a general forward
proxy or TLS interceptor. A trusted upstream can echo
its own credential. Credential custody also requires separate worker
filesystems/identities and egress policy: routing settings alone are not an OS
sandbox.

### Removing incoming request headers

Your gateway might add an employee ID, visitor IP or sign-in assertion for the
proxy that the upstream provider shouldn't receive. The proxy passes through
unfamiliar headers by default. If you can't remove them at the gateway:

1. Open **Admin → Request headers**. Choose a preset or enter one header name
   per line. You can combine presets; they add missing rules to the draft.
2. Review the list. A rule removes **all incoming values** for that name, even
   if the client, rather than the gateway, supplied it. Edit or delete any line.
3. Choose **Save header rules**. Changes apply to new requests without a restart
   or new client approvals. Save an empty list to clear the additional rules.

For `--config`, edit the top level of the **proxy server's** YAML, not the
client's `proxy:` block, then choose **Reload file**:

```yaml
strip_request_headers:
  - X-Employee
  - X-Internal-*
```

Names ignore case. A single trailing `*` matches a prefix. Use up to 32 unique
entries of at most 128 bytes each. Don't include values, a bare `*`, or patterns
that match the loop markers `CDN-Loop` or `Via`.

These rules apply to request headers and trailers for **all providers and
relays**, including WebSocket handshakes, but not native CONNECT tunnels.
They don't change how the proxy authenticates clients or its built-in header
protections. The proxy can still add a header of the same name afterwards,
for example a configured provider header or a relay's approved client value.

Presets add missing rules to your draft. Only the edited list is saved.
Updates to presets never change saved rules. If you used the earlier, narrower
Cloudflare preset, choose **Cloudflare Tunnel** again to add the two prefixes,
then review and save.

| Preset | Headers to remove |
| --- | --- |
| Cloudflare Tunnel | `CF-*`, `X-CF-*`, `True-Client-IP` |
| Tailscale Serve | `Tailscale-User-Login`, `Tailscale-User-Name`, `Tailscale-User-Profile-Pic`, `Tailscale-App-Capabilities` |
| AWS ALB sign-in | `X-Amzn-Oidc-Accesstoken`, `X-Amzn-Oidc-Data`, `X-Amzn-Oidc-Identity` |
| Google IAP | `X-Goog-Authenticated-User-Email`, `X-Goog-Authenticated-User-Id`, `X-Goog-IAP-JWT-Assertion` |

**Using Cloudflare AI Gateway?** `CF-*` also removes client-supplied AI Gateway
headers such as `cf-aig-metadata` and Cloudflare's `CF-EW-Via` loop marker on
all routes. If you need those fields, replace `CF-*` with specific names or a
narrower prefix such as `CF-Access-*` before saving.

**If an upstream returns 403 only through a tunnel**, compare a direct request
and a tunneled request using synthetic data and a controlled upstream. If a
[private debug capture](#debug-payload-capture) already exists, expand the row in
**Requests** and choose **View header summaries** or **View raw payload**.
Compare `request.headers` with `upstream-request.headers`. Both previews are
bounded; a removed header can still appear in the first. Capture can include
unredacted bodies; don't enable it routinely or share captures.

[Cloudflare Transform Rules](https://developers.cloudflare.com/rules/transform/request-header-modification/)
can't remove most `CF-*` or `X-CF-*` headers. In [one reported deployment](https://github.com/term-llm/term-llm/pull/1486),
the ChatGPT model list still returned 403 with the earlier preset. Adding both
prefixes restored access, but the triggering header wasn't isolated.

## Storage and operations

State defaults to the user config directory's `term-llm/proxy`; override with
`--state-dir`. Run one process per store. `proxy.db` holds plaintext credentials,
client hashes/grants and history; `admin-auth/` holds passkeys/sessions. Native
Claude and Antigravity shared sign-ins use authenticated ciphertext keyed to
proxy-owned material, but the database is not a general encrypted vault. Use
0700 directories and 0600 files and owner-only Windows ACLs. No credentials are stored in browser storage. Protect
backups like credentials; use consistent SQLite backup or stop the process, not a
live DB-only copy. Include `claude-forward-ca-v2.pem` and `agy-forward-ca-v2.pem`
for the native integrations you use. Each private key is also needed to decrypt
that provider’s stored sign-in. Losing one requires a new operator sign-in for
that provider.
General ledger writes use WAL/NORMAL; credential custody uses FULL-synchronous
commits before returning tokens or dispatching refreshes.

Schema v5 replaced browser pairing with the native Claude vault. Schema v6 adds
admin API key hashes and provisioning metadata; existing clients stay browser-managed. The v5 binary rejects v6 for read-write use: stop
older writers before upgrading, and restore a protected backup to downgrade.
The proxy allows up to 1,024 active clients and keeps up to 4,096 client rows;
new clients can evict the oldest revoked rows without removing history. In the
admin UI, open **Clients → Revoked** to permanently delete one client or select
**Delete all revoked**. The **Requests** page still shows their past activity,
and spending history is kept.

```sh
term-llm serve proxy health --host 127.0.0.1 --port 8082
```

Health checks local readiness, not vendors. General `--debug-raw` and profiling
are refused; payload capture has a separate explicit opt-in below.
Defaults: 64 concurrent requests, 64 MiB body, 15-minute request timeout, 30-day request
history. CLI flags override these. Retention is batched; monitor disk. Shutdown
stops admission, drains for 20 seconds, then cancels remaining work.

A response has to start within the request timeout. After that it can take as long
as it likes, but is cut off if it sends nothing for that long. A client that stops
reading is dropped after the same time. MCP requests have to finish within it.

### Provider spending limits (schemas v16–17)

The upgrade leaves existing providers uncapped. It adds a record of future
provider renames so a spending limit follows a rename in the UI without
rewriting request history or repricing past calls. The proxy builds compact
spending summaries alongside the existing 15-minute timeline summaries.
The first read after upgrading can take longer while those summaries rebuild.
Back up proxy state first: older binaries cannot open the upgraded store.

### Structured signing secrets (schema v14)

JSON and PEM signing secrets stored through the UI are encrypted separately
from ordinary text keys, which remain plaintext. Protect and back up
`secret-custody.key` in the state directory along with the database. Losing
this file prevents recovery of the signing secrets. Anyone with both files
can decrypt them. Restore the matching key as a private regular file (`0600`,
state directory `0700`). Missing or corrupt keys, duplicate names across custody
tables or ciphertext that fails authentication stop startup rather than silently
replacing credentials. Restore a consistent backup before restarting. If no
matching backup exists, provision a fresh state directory, re-import a reviewed
configuration, reissue signing keys and clients, and approve access again.

For operator YAML you can declare `{format: json, stored: analytics-sa}` before
provisioning `analytics-sa` through the UI. Until the signing secret is stored,
its exchange is unavailable; other routes remain usable. Clients you approve
before then can use the relay once it is stored. Operator-supplied secret files
are still managed externally.
Older binaries cannot open the upgraded store; back up before upgrading.

### Upgrade to stored providers (schema v9)

Back up the proxy state and any operator YAML. Upgrade and restart the proxy
and term-llm clients together: discovery v1 has no compatibility alias.

- **Database mode:** v9 migrates existing routes into stored providers and drops
  secret origin bindings without changing key values. If the migration aborts,
  the proxy does not start and a v8 database stays at v8. Follow the reported
  remediation with the previous build, then retry, or restore the backup.
- **File mode:** convert the operator YAML before restarting. Add `provider` to
  every route, `profile` to preset routes, and a matching entry under `providers`
  with a `label` and any old client hints nested under `client`. Remove `origin:`
  from secret declarations. For Claude, change the old profile, canonical
  route and provider name, and account `kind: claude-code` to `claude-bin`;
  replace `/claude-code/` with `/claude-bin/` if using the old canonical prefix.
  Keep existing account names and noncanonical route names. YAML import also
  rejects legacy fields.
- **Legacy `allow` entries:** remove or rewrite any entry containing `*` on a
  route or subpath rule before upgrading. v9 refuses to reinterpret a legacy
  literal `*` as a wildcard. Add any intended catch-all after migration, and
  reapprove the affected routes.
- **Claude workers:** the canonical route moved from `/claude-code/` to
  `/claude-bin/`, with no alias. Existing grants for the migrated route move
  with it. Update any copied provider YAML or explicit route URLs. Workers must
  re-run the copied Claude launcher command with the new URL because native
  client state is keyed by the route root.
- **Proxy-all search:** when the proxy does not advertise Exa MCP, You.com or
  Keenable, the client no longer sends its own `EXA_API_KEY`, `YDC_API_KEY` or
  `KEENABLE_API_KEY` to those backends. They use the vendor's keyless limits.
  To keep direct, keyed access, add the provider to `proxy.direct`, for example
  `proxy.direct: [exa]`.

### Shorter built-in provider labels (schema v11)

On upgrade, the proxy shortens old built-in default labels in stored
configuration (for example, **Grok plan** becomes **Grok**). A label changes
only if it exactly matches the old default for a route profile the provider
owns. Custom labels, provider IDs, URLs, grants, and credentials stay as they
are. If you use operator YAML, you can update its `label` fields yourself;
the proxy does not rewrite the file. Back up your state before upgrading:
older binaries reject the newer schema marker.

### Home timeline rollups (schema v12)

The upgrade leaves frozen money evidence unchanged. The proxy builds its local
chart index in the background, newest intervals first. Long chart requests can
briefly return “History is still being indexed”; retry or use a shorter range.
Back up state before upgrading; a v11 proxy will not open v12 state for writes.

### Debug payload capture

Capture is **off by default**. Open **Debug** in the signed-in proxy UI to enable
or disable it without restarting, and inspect captured request/response payloads.
Enabling requires confirmation that raw data may contain secrets. Disabling stops
capture, including active streams, without interrupting forwarding. The toggle
persists across restarts; `--debug-payload-dir` always starts with capture on.

Without a directory flag, captures use `<state-dir>/debug-payloads`. To choose
another private archive and start with capture enabled, keep your other startup
options and add:

```sh
term-llm serve proxy --debug-payload-dir ./tmp/proxy-payloads
```

**Sensitive:** payloads contain unredacted prompts, replies, tool data and any
body-embedded secrets. A trusted upstream may echo credentials into its body.
Keep this directory out of source control, shared/synced folders and ordinary
backups. Capture uses private directories/files (0700/0600, owner-only Windows
ACLs), rejects symlinks and requires exclusive archive ownership. Do not enable
it routinely in production. Startup prints a warning; file I/O can affect latency.

Each dispatched request gets a directory named for its proxy request ID (also
returned in `X-Term-LLM-Proxy-Request-ID`), containing:

- `request.body` and `response.body`: binary-safe bytes consumed on the forwarding
  path; empty or unread streams may have no file.
- `request.headers`, `upstream-request.headers`, and `upstream-response.headers`:
  bounded header previews from the client, after the proxy applies upstream
  credentials, and from the upstream response. Compare the first two to see
  whether the proxy substituted a credential. Bearer tokens show at most their
  first three characters. Other values are shown unless the header name looks
  sensitive; see [Choose which header values are hidden](#choose-which-header-values-are-hidden).
- For upgraded WebSockets, `websocket-client.frames` and
  `websocket-server.frames`: raw wire frames, **not decoded JSON messages**.
- `manifest.json`: bounded metadata, response format, reported model/usage when
  available, and per-stream bytes seen/stored, EOF, truncation and error flags.
  While active, files may grow and the manifest is preliminary. `finished` means
  capture finalization, **not** proof of a complete payload; inspect those flags.

The proxy's own credentials are never recorded in full in header previews.
Bodies are not redacted, decompressed, replayed or pre-read. Captures describe consumed
transport bytes, not proof that all upstream work reached the client. Capture
failures do not fail forwarding. Local pre-dispatch denials are not captured.
To inspect one request, expand its row in **Requests** and choose **View raw
payload** or **View header summaries**. The button appears when that request has
stored capture data, even if capture has since been turned off. Expanding the row checks availability;
it does not fetch payload bytes or turn capture on. Close the row to return to the
same filtered list. The signed-in **Debug** view also lists captures and shows
bounded previews, including manifests, HTTP bodies, and WebSocket frames.

In either view, select `response.body` for an uncompressed **AWS EventStream**
to see decoded events. The proxy verifies frame checksums and unwraps Bedrock's
base64 `bytes` field so you can read the model's JSON, including text deltas and
usage. WebSocket frame files also open decoded, with client masking removed.
Both previews show wire offsets. Use **Raw bytes** to see the original capture.
Binary, compressed, and incomplete data are identified rather than guessed at.
Decoding is on demand; it does not change the archive.
Payloads are displayed as text, not HTML, and never saved in browser storage.
Only this fixed archive and allowlisted capture files can be inspected; this is
not a general log-file browser. Normal request exports still exclude bodies.
Debug inspection requires the same authenticated administrator session and
same-origin protections as other administration; capture changes require CSRF.

#### Choose which header values are hidden

Header summaries hide a value when the header **name** matches a pattern. To see
or change the patterns, open **Debug → Hidden header values**. Enter one regular
expression per line ([RE2 syntax](https://github.com/google/re2/wiki/Syntax)).
Patterns ignore case and match anywhere in the name. The defaults are:

```text
auth
cookie
credential
csrf
xsrf
jwt
oidc
key
otp$
pass(word|wd|phrase)
secret
session
signature
token([^s]|$)
```

For example, add `^x-employee` to hide more, or remove `session` to show session
IDs. An empty list hides no names. **Restore defaults** fills in the original
list for you to review and save. Changes apply to new requests, survive restarts
and don't alter existing captures. These patterns aren't part of the
proxy YAML or its exports.

Whatever the patterns, summaries hide the header carrying the client's proxy
credential and any header your proxy configuration sets, and shorten
`Authorization` as described above. In values that are shown, known proxy
secrets and recognizable credentials are replaced with `[redacted]`. That check
is best effort: if a client sends a secret under an ordinary-looking name, add
the name to the list. Repeated headers are joined with commas, and `…` marks a
value cut at 2,000 bytes.

#### Capture limits

Defaults are **4 MiB per body/WebSocket direction**, **2,560 MiB (2.5 GiB) archive bytes** and
**1,000 request captures**. Override byte limits with
`--debug-payload-max-bytes` (1 byte–64 MiB) and
`--debug-payload-max-total-bytes` (32 KiB–4 GiB). The archive rolls: when a byte
or count limit would be exceeded, the proxy removes the oldest inactive captures
first, including captures kept across restarts. In-flight captures are never
removed. If there is still not enough room, capture can be skipped or truncated
without interrupting proxy traffic. The request ledger is unaffected. The raw
preview reads at most 64 KiB per page and indicates separately when a capture
lost the tail. For a one-off larger capture, use `--debug-payload-max-bytes
8388608` (8 MiB per body or direction); this does not restore data omitted from
an existing capture. Disable capture after debugging; an enabled toggle stays on
across restarts until you turn it off.

### What is and is not verified

Synthetic upstreams, native-binary fixtures and client/browser fixtures cover scoped
routing, the launcher environment, CA handling, vault placeholders, token exchange
and refresh, cancellation, consent and charts. They do not prove live vendor
issuance, subscription acceptance, live native sign-in or billing. The
Antigravity fixtures use synthetic OAuth and Google endpoints, not a real
Google account. Cursor, Vibe and
exact custom-URL mappings remain gated. No invoice/refund, FX, plan-quota or hard financial-limit
support is claimed.

See the [deployment example](https://github.com/term-llm/term-llm/tree/main/examples/proxy)
for containers; state and upstream keys must stay off workers.
