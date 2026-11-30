# 0003. One app per host, chosen from the repository's host

- Status: Accepted
- Date: 2026-11-30

## Context
A GitHub App belongs to one GitHub instance. A user who works on github.com and on
GHE.com tenants (`foo.ghe.com`) needs a separate app, App ID and private key for
each tenant. The config described a single app, so switching meant editing the
config or exporting `GHAPP_*` variables, and forgetting to switch sent the wrong
key to the wrong host.

## Decision
`config.json` gains a `hosts` map keyed by host name, with the same fields as the
top-level app. The top-level app stays the default, so existing configs keep
working. The host is chosen in this order:
1. the host git asks the credential helper about, or a `host/owner/repo` argument;
2. `GHAPP_HOST`;
3. the `origin` remote's host, if an app is configured for it;
4. the top-level app's host.

Without a `hosts` map, `GHAPP_HOST` still moves the single app, as before. With a
`hosts` map, it only selects one. Host names match case-insensitively. An HTTPS
port is part of the host (`ghe.example:8443`), as it is in git credential requests.
An explicitly named host with no app is an error. The credential helper ignores
it, so git can fall back to other helpers. When `api_url` isn't set it's derived
from the host: `api.<host>` for `*.ghe.com`, `/api/v3` for Enterprise Server.
Token and identity caches include the host, because App IDs are only unique
within one instance.

## Rejected alternatives
- **Named profiles chosen with `--profile` or `GHAPP_PROFILE`**: rejected because
  the agent would have to pick the right profile on every call. A wrong or
  forgotten choice signs for the wrong host, and the repo already says which
  host it is on.
- **A separate config file per host, selected with `GHAPP_CONFIG` (e.g. via
  direnv)**: rejected because it relies on per-directory shell setup that agents
  and git's credential helper don't reliably inherit.
- **A wildcard entry such as `*.ghe.com`**: rejected because every tenant is a
  separate instance with its own app. One key can't serve two tenants.
- **Inheriting missing fields from the top-level app**: rejected because a
  half-filled entry would quietly send the github.com App ID with the tenant's key.
  An incomplete entry is an error instead.
- **Routing every configured host through ghapp in each `exec`**: rejected for
  now because `exec` sets `GH_TOKEN` and the git identity for one app. Git traffic
  to a second host in the same command isn't covered. This is listed as a
  limitation.

## Consequences
- Running inside a clone picks the right app with no flags.
- Outside a clone, use `host/owner/repo` or `GHAPP_HOST`; otherwise the top-level
  app is used.
- `GHAPP_APP_ID` and the other overrides apply to whichever app is chosen.
- For non-github.com hosts without `api_url`, the default API URL changes from
  api.github.com, which was wrong for them, to the host's own API.
- Existing token caches are not reused after upgrading, so the first command
  mints a new token.
