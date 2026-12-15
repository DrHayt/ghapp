# 0004. One command per write

- Status: Accepted
- Date: 2026-12-15

## Context
Users deny `git push`, `gh pr` and `gh api` so that agents can't act as them, and
expect `ghapp exec -- git push` to stay possible. Text rules can't express that well:
`exec` runs anything, so allowing it allows merges and approvals too. Claude Code's
auto mode also applies a deny rule to wrapped forms of the denied command, so the
`exec` form is now refused along with the bare one.

## Decision
Each write agents need has its own command: `commit`, `push`, `pr create`,
`pr comment` and `pr reply`. They act only on the repo `origin` points at.

- `push` and `pr` mint an uncached token for that repo, with only the permission
  needed. `commit` gives git and its hooks no token. If the bot's identity isn't
  cached, it is looked up with an uncached token that can only read metadata.
- `commit` takes a short, fixed list of options and always passes `--no-gpg-sign`,
  plus `--reset-author` when amending.
- `push` takes no arguments. It pushes the current branch to the same name by URL
  and full refspec, so git config can't force it. It clears inherited
  `http.extraHeader` values, outranks URL rewrite rules, and stops if a rule for the
  exact URL could still win. It refuses the default branch.
- `pr` calls the REST API directly. There is no merge, approve or review command.

## Rejected alternatives
- **`exec` plus a hook that blocks only bare commands**: rejected because the hook
  must parse shell text, every user has to install it, and `exec` still carries the
  app's full token.
- **Pass-through `ghapp push [git push args]`**: rejected because `--force`,
  `--delete` and `HEAD:main` would be covered by the same allow rule.
- **Pass-through `ghapp commit [git commit args]` that rejects bad options**: rejected
  because it was tried and failed. Finding `--author` or `-S` reliably means copying
  git's option parser, including abbreviations and option values, and `-C` and
  `--amend` also keep another author.
- **Run `gh pr create` inside `ghapp pr`**: rejected because it needs `gh`, and its
  flags grow without review. The cost is that reviewers, labels and `--fill` are
  missing.
- **Always request `workflows: write` for pushes**: rejected because GitHub refuses
  to mint a token with a permission the app lacks, which would break every push. It
  is requested only when unpushed commits touch `.github/workflows`.

## Consequences
- Each command can be allowed, asked about or denied by name. A new write needs a
  code change; anything else still needs `exec`.
- The limits hold only for these commands. An agent allowed to run `exec`, `token`
  or arbitrary programs can still get the full token, so branch protection remains
  the real limit.
- Only the default branch is refused; other protected branches rely on GitHub.
- `push` needs one more API request, to look up the default branch.
- An agent's classifier may still treat `ghapp push` as a denied `git push` unless
  the user's rules or instructions say it is the approved route.
