# ChatGPT / Codex subscription as an LLM provider for ARTEX

This add-on gives ARTEX a new provider format, **ChatGPT / Codex subscription**, that runs on
your ChatGPT subscription (Plus, Pro, Business, Enterprise, Edu) through OpenAI's Codex service
instead of an OpenAI API key. There is no API key and no per-token billing; your plan's usage
limits apply.

It is written as an isolated add-on: nearly all of the code lives in new files, and the changes
to existing ARTEX files add up to about 200 lines of small hooks. That keeps merging updates
from the main ARTEX repository straightforward (see [Keeping up to date](#keeping-up-to-date)).

---

## Contents

1. [Before you start](#before-you-start)
2. [Install from scratch](#install-from-scratch)
3. [Sign in and use it](#sign-in-and-use-it)
4. [Headless setup without the UI (optional)](#headless-setup-without-the-ui-optional)
5. [How it works](#how-it-works)
6. [Keeping up to date](#keeping-up-to-date)
7. [Removing the add-on](#removing-the-add-on)
8. [Troubleshooting](#troubleshooting)
9. [Limitations and caveats](#limitations-and-caveats)
10. [What changed in the repository](#what-changed-in-the-repository)
11. [Running the tests](#running-the-tests)

---

## Before you start

- **A ChatGPT subscription with Codex access.** Plus, Pro, Business, Enterprise or Edu. A free
  account does not include Codex.
- **A browser you can sign in with ChatGPT in.** The sign-in is a device login: ARTEX shows a
  link and a one-time code, you enter the code on OpenAI's page.
- **The same requirements as ARTEX itself**: Docker and Docker Compose for the recommended
  install, ports 8787 (console) and 8788 free. See `INSTALL.md` for details.
- **Git** if you apply the patch to a fresh checkout (recommended, because it makes updates easy).

> This integration is **not an official OpenAI API**. It uses the same sign-in and backend as the
> Codex CLI. OpenAI tolerates third-party clients there today, but can change the backend at any
> time, and your account and plan terms apply. Keep a normal API-key profile as a fallback if your
> work must not be interrupted.

---

## Install from scratch

### Step 0: get the patched source

You need the ARTEX source with the add-on applied. Pick one of the two ways below.

**Way A, recommended: apply the patch to a fresh checkout of ARTEX.**

```bash
git clone https://github.com/BaaRai/ARTEX.git
cd ARTEX
git checkout -b codex-subscription          # your own branch, main stays untouched
git am /path/to/0001-Add-ChatGPT-Codex-subscription-as-an-LLM-provider.patch
```

`git am` applies the change as one commit and keeps its description. If ARTEX has moved on since
the patch was made and the apply stops with a conflict, run `git am -3` instead and resolve the
few marked lines (they are the hook lines listed under [What changed](#what-changed-in-the-repository)),
then `git am --continue`.

**Way B: use the full source archive.**

Unpack `ARTEX-codex-subscription-src.tar.gz` and `cd` into the folder it creates. It already
contains the add-on. This way has no git history, so applying later updates means downloading a
new archive or switching to Way A.

If you want to keep this checkout for a long time, fork ARTEX on GitHub, add your fork as `origin`
and push the branch; that makes [Keeping up to date](#keeping-up-to-date) a two-command job.

### Step 1: install ARTEX from this checkout

The add-on is compiled into ARTEX, so you install exactly as the ARTEX install guide describes,
from the folder that contains the patched source. **Prebuilt images do not include the add-on**:
do not use `docker-compose.ghcr.yml`; build from this checkout.

Option 1, one-click script:

```bash
./install.sh        # choose "1) all-Docker"
```

Option 2, Docker Compose by hand:

```bash
[ -f .env ] || cp .env.example .env
# in .env: set POSTGRES_PASSWORD and ARTEX_RUNNER_TOKEN (openssl rand -hex 32)
docker compose build artex artex-runner
docker compose --profile build-only build artex-worker artex-egress-proxy
docker compose up -d
```

Both ways take a while the first time because the images are built locally.

### Step 2: first-time setup of ARTEX

Open <http://localhost:8787>. On the first visit, `/setup` asks for a one-time setup token:

```bash
docker compose logs artex | grep "Setup token"
```

Paste the token and choose the console password. ARTEX is now installed and waiting for a model.

---

## Sign in and use it

1. Sign in to the ARTEX console and open **AI & Tools → LLM** in the sidebar
   (<http://localhost:8787/system/llm>).
2. Click **New model profile**.
3. Fill in a **Name**, for example `ChatGPT Plus`.
4. Under **Format**, choose **ChatGPT / Codex subscription**. The form changes: the endpoint is
   fixed (`https://chatgpt.com/backend-api/codex`), and the API-key field is replaced by a
   **Sign in with ChatGPT** button.
5. Click **Sign in with ChatGPT**. ARTEX shows a link and a one-time code.
6. Open the link, sign in with the ChatGPT account of your subscription, and enter the code.
   If you use a proxy to reach OpenAI, enter it in the profile's **Proxy** field *before* starting
   the sign-in.
7. ARTEX notices within a few seconds and shows **Signed in: ChatGPT sign-in · your@email**.
   The sign-in is kept in the browser's memory only until you save the profile.
8. Click the **refresh icon next to the Model field** to load the models of your plan, and pick
   one. You can also type a model ID by hand.
9. Click **Test connection**. It should report `Connected` with the model's reply.
10. Click **Create**. The sign-in is now stored encrypted in ARTEX's database, exactly like an
    API key for other profiles.
11. Click **Set as active** on the new profile's card. ARTEX now uses your subscription for all
    agents that do not bind a specific profile.

That is all. From here on ARTEX refreshes the sign-in by itself and keeps it across restarts.

If you already use the Codex CLI on another machine, you can skip the device login: copy that
machine's `~/.codex/auth.json` into the sign-in file described under
[Headless setup](#headless-setup-without-the-ui-optional). In the UI, the device login is the way
to sign in.

### Using the subscription alongside other profiles

The profile behaves like any other profile. You can keep API-key profiles next to it, order them
by priority for failover, exclude the subscription from the pool, or bind it to specific agents.
When your plan's usage limit is reached, ARTEX treats the profile as exhausted for that time and
fails over to the next profile, so a task does not stall on a limit that only resets after hours.

---

## Headless setup without the UI (optional)

For a server you configure only through `.env`, set the provider to the subscription format and
hand it a sign-in. The sign-in blob is JSON; the simplest source is the Codex CLI's `auth.json`
from a machine where you ran `codex login`.

```dotenv
ARTEX_LLM_PROVIDER=codex-chatgpt
ARTEX_LLM_MODEL=<model ID your plan offers>   # as shown by the Codex CLI or the ChatGPT Codex page
ARTEX_LLM_API_KEY=<contents of ~/.codex/auth.json, on one line>
# Recommended: keep the sign-in in a file so refreshed tokens survive restarts.
ARTEX_CODEX_AUTH_FILE=/opt/artex/data/codex-auth.json
```

Notes:

- Put the contents of `auth.json` into the file named by `ARTEX_CODEX_AUTH_FILE` (preferred) or
  into `ARTEX_LLM_API_KEY`, not both. With only the variable, the sign-in still works but may need to
  be redone after a restart, because OpenAI rotates the refresh token and the variable cannot be
  updated. Mount the file as a volume in Docker.
- Do **not** point `ARTEX_CODEX_AUTH_FILE` at the Codex CLI's own `auth.json`: the CLI rewrites
  that file independently. Use a copy.
- Without the UI there is no device login; the model ID has to be entered by hand.

`ARTEX_LLM_PROVIDER` configured this way is the fallback used while no profile is active in the
database. A profile created in the UI takes precedence once it is set active.

---

## How it works

- **Sign-in.** A standard OAuth device login against `auth.openai.com` with the public client ID
  of the Codex CLI, the same flow `codex login --device` uses. ARTEX never sees your password.
- **Storage.** The resulting tokens are stored as the profile's "key", sealed at rest with
  ARTEX's secret key like every API key. They are never sent back to the browser after saving;
  the UI only shows the label `ChatGPT sign-in · <email>`.
- **Requests.** On the wire the profile is the OpenAI *Responses* format that ARTEX already
  speaks, pointed at the subscription backend. The add-on adds the account's bearer token and
  account header, and shapes each request the way the backend requires (`store=false`,
  `stream=true`, non-empty `instructions`, list `input`). Calls that ask for a single JSON reply
  (side questions, context compaction, the dreamer pass) get the stream assembled back into JSON.
- **Refresh.** Access tokens expire. The add-on refreshes them shortly before expiry and once
  more if the backend rejects a token, then writes the new tokens back to the profile (or the
  sign-in file). All agents sharing a profile share one refresh, so the refresh token is never
  used twice. A refresh token OpenAI no longer accepts is reported as "sign in again" and the
  profile fails over instead of retrying.
- **Model list.** The Model field's refresh button asks the backend which models your plan may
  use.
- **Fixed endpoint.** A base URL typed into the form is ignored; the sign-in can only ever be
  sent to OpenAI's backend. A proxy is still honoured.

---

## Keeping up to date

The add-on lives in one commit on top of ARTEX's `main`. To take in new ARTEX releases:

```bash
cd ARTEX
git remote add upstream https://github.com/BaaRai/ARTEX.git   # once
git fetch upstream
git merge upstream/main                                        # or: git rebase upstream/main
```

Then rebuild and restart exactly as for a normal update: `./update.sh` from this checkout, or the
two `docker compose … build` commands from the install guide followed by `docker compose up -d`.
Your database, profiles and sign-in are kept.

Because the add-on touches existing files only in a few short places, a merge normally completes
by itself. If git reports a conflict, it will be in one of the hook lines listed below; keep both
sides (ARTEX's new lines plus the `codex-chatgpt` case next to them) and run
`git add -A && git merge --continue`. Then run the tests in [Running the tests](#running-the-tests).

ARTEX releases roughly every two weeks. `update.sh` runs `git pull --ff-only`, so it works on
this branch as long as you merge upstream first as shown above.

If you keep the branch on your own GitHub fork, a scheduled workflow can do the merge for you.
Save this as `.github/workflows/sync-upstream.yml` in the fork (it is not part of the patch):

```yaml
name: Sync with upstream ARTEX
on:
  schedule: [{ cron: "0 6 * * *" }]
  workflow_dispatch:
permissions: contents: write
jobs:
  sync:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with: { fetch-depth: 0, ref: codex-subscription }
      - run: |
          git config user.name "github-actions[bot]"
          git config user.email "github-actions[bot]@users.noreply.github.com"
          git remote add upstream https://github.com/BaaRai/ARTEX.git
          git fetch upstream
          if git merge upstream/main; then
            git push origin codex-subscription
          else
            git merge --abort
            echo "::error::Merge conflict with upstream; merge by hand"
            exit 1
          fi
```

On a conflict it stops without pushing, and you merge by hand.

---

## Removing the add-on

1. In **AI & Tools → LLM**, set another profile active, then delete the ChatGPT subscription
   profiles.
2. Switch the checkout back to stock ARTEX (`git checkout main && git pull`, or clone anew) and
   rebuild.
3. The add-on added one database migration. A stock ARTEX build refuses to start on a database
   that records a migration it does not know, so remove that record once:

   ```bash
   docker compose exec -T postgres psql -U artex -d artex -c \
     "DELETE FROM schema_migrations WHERE name='codex_chatgpt_profiles.sql';"
   ```

   (Use the database user and name from your `.env` if they differ.) The migration itself only
   widened the list of allowed profile formats, which stock ARTEX accepts.

---

## Troubleshooting

**"Sign in with ChatGPT" reports an error immediately.**
The server could not reach `auth.openai.com`. Check the ARTEX container's internet access, or set a
proxy in the profile's **Proxy** field before signing in. ARTEX refuses proxy URLs that point at
private or local addresses unless they are listed in `ARTEX_LLM_PRIVATE_ENDPOINTS`.

**The sign-in page does not accept the code.**
Codes expire after 15 minutes. Click **Sign in with ChatGPT** again for a new code. Enter the code
on the page exactly as shown, with the dash.

**Signed in, but "Test connection" fails with "sign in again".**
OpenAI rejected the refresh token. This happens when the same sign-in is also used and refreshed
by another program at the same time (for example the Codex CLI sharing the same
`ARTEX_CODEX_AUTH_FILE`). Sign in again and give ARTEX its own sign-in.

**"Test connection" fails with HTTP 403 or an HTML error page.**
OpenAI's edge is refusing the request. Set the profile's **User-Agent** (advanced settings) to a
value OpenAI accepts, or route the profile through a proxy in a supported region.

**"The usage limit has been reached."**
Your plan's Codex limit for the current window is used up. ARTEX fails over to the next profile if
one exists; otherwise tasks wait until the limit resets. The reset time is in the message.

**The model list is empty or loading fails.**
Load the list again after a successful sign-in; the backend occasionally answers slowly. You can
always type the model ID that the Codex CLI or the ChatGPT Codex page shows for your plan.

**"device sign-in is not available for this ChatGPT account".**
OpenAI does not offer device login for this account (some Enterprise workspaces). Sign in on a
machine with the Codex CLI (`codex login`) and use `auth.json` as described in the headless setup.

**The profile shows "No Key configured".**
The profile was saved without a sign-in. Edit it, sign in, and save again.

---

## Limitations and caveats

- **Unofficial integration.** The backend is not a public API and OpenAI can change it without
  notice. If it does, the endpoint, issuer and headers can be overridden with environment variables
  (`ARTEX_CODEX_ISSUER`, `ARTEX_CODEX_BACKEND_URL`, `ARTEX_CODEX_ORIGINATOR`,
  `ARTEX_CODEX_OPENAI_BETA`) without a code change.
- **Plan limits apply.** Requests count against your ChatGPT plan's Codex usage. Heavy autonomous
  runs can exhaust a Plus or Pro limit faster than interactive use.
- **One sign-in per profile.** Each subscription profile holds one ChatGPT account. Two profiles
  with the same account are two separate sign-ins.
- **The sign-in is a credential.** Anyone with access to the ARTEX database *and* its secret key
  can use the signed-in account. Treat backups accordingly.
- **Add-on labels are English only.** The new texts in the settings form are not translated, so
  the add-on does not have to touch ARTEX's translation files (which change often upstream).
- **Terms.** Using a subscription outside OpenAI's own apps is your responsibility under the
  OpenAI terms for your account.

---

## What changed in the repository

New files (all of the add-on's logic):

| File | Purpose |
|---|---|
| `agent/codex_gateway.go` | Sign-in protocol, token refresh and shared state, request shaping, stream assembly, model list |
| `server/codex_login.go` | The two sign-in HTTP endpoints, model listing for the format, write-back of refreshed tokens |
| `db/codex_auth.go` | Store refreshed tokens / the account label on a profile |
| `db/migrations/codex_chatgpt_profiles.sql` | Allow the new profile format in the database |
| `web/src/app/(main)/system/llm/_components/codex-sign-in.tsx` | The sign-in UI in the profile form |
| `agent/codex_gateway_test.go`, `server/codex_login_test.go`, `web/.../_state/codex-subscription.test.mjs` | Tests |
| `docs/codex-subscription.md` | This document |

Existing files, each changed only by small hooks:

| File | Change |
|---|---|
| `agent/provider.go` | The `codex-chatgpt` cases in the environment and form config paths, the provider name, and the transport hook in `NewProvider` |
| `server/server.go` | The two routes; the sign-in identity on profiles built from the database; the same for the connection test |
| `server/server_mgmt.go` | Validation when saving the profile; the model-list branch; attaching the token write-back to guarded providers |
| `db/schema.sql` | The allowed-format list (two lines) |
| `telemetry/genai.go` | Provider name for telemetry (two lines) |
| `web/src/lib/types.ts`, `web/src/lib/api.ts` | The new format value; the two API calls |
| `web/src/app/(main)/system/llm/page.tsx` and its `_state/` files | The format in the dropdown and the form behaviour |
| `.env.example` | Documented environment variables |

No existing behaviour is changed for the other formats: every hook is keyed on the new format.

---

## Running the tests

Go, from the checkout (the server tests need PostgreSQL; without `ARTEX_PG_DSN` they skip):

```bash
export ARTEX_PG_DSN='postgres://user:password@localhost:5432/artex?sslmode=disable'
go test ./agent/ -run 'Codex' -count=1
go test ./server/ -run 'Codex' -count=1
go test ./agent/ ./server/ ./db/ ./llmpool/ ./llmpolicy/ ./telemetry/
```

Web:

```bash
cd web && npm ci
npx tsc --noEmit -p tsconfig.json
npm run test:reducers
npm run test:i18n
```

The agent tests run the whole path against a simulated OpenAI sign-in server and subscription
backend: device login, token exchange and rotation, refresh before expiry and on rejection (once,
under concurrency), request shaping, stream assembly, usage-limit mapping and the model list. The
server tests cover the HTTP endpoints and, with a database, the complete life of a saved profile.
