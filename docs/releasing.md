# Branches, releases and versioning

gomcp is a public, [MIT-licensed](../LICENSE)
[GitHub repository](https://github.com/seanmmitchell/gomcp). Source, pull
requests, workflow runs and releases are publicly accessible, and anyone can
open an issue or a pull request.

## Branches

| Branch | Holds | Receives | Merge method |
|---|---|---|---|
| `dev` (default) | the next release, always releasable | pull requests from feature branches, forks and Dependabot | squash |
| `main` | released code; every release is a tag on `main` | pull requests from `dev` only | merge commit |

Work happens on short-lived branches cut from `dev` (or in a fork), merged
back with a pull request into `dev`. `main` advances only when a release is
cut, by one merge commit from `dev` per release. A fix for a released version
goes into `dev` like any other change and ships as a patch release; `main`
never takes changes that `dev` does not have.

## Branch rules

The rulesets in [`.github/rulesets/`](https://github.com/seanmmitchell/gomcp/tree/dev/.github/rulesets) enforce this model:

| Ruleset | Applies to | Enforces |
|---|---|---|
| `dev` | `dev` | no deletion or force push; changes only through pull requests, squash-merged, with resolved review threads; linear history; required checks |
| `main` | `main` | the same, but merge commits only (no linear history), signed commits required, plus the `Release PR source` check, which fails unless the pull request comes from `dev` of this repository |
| `release-tags` | tags `v*` | release tags cannot be deleted, moved or force-pushed |
| `release-tag-creation` | tags `v*` | only repository admins and deploy keys may create release tags |
| `release-branch-names` | branches `v*` | nobody may create a branch named like a release tag |

Required checks on both branches: `Lint, vulnerabilities, release build`,
`Test (ubuntu-latest)`, `Test (macos-latest)`, `Test (windows-latest)` (all
from [`ci.yml`](https://github.com/seanmmitchell/gomcp/blob/dev/.github/workflows/ci.yml)), `No DO NOT MERGE label` (from
[`do-not-merge.yml`](https://github.com/seanmmitchell/gomcp/blob/dev/.github/workflows/do-not-merge.yml)),
`Socket Security: Pull Request Alerts`, `GitGuardian Security Checks` and
`Agent docs` (from [`agent-checks.yml`](https://github.com/seanmmitchell/gomcp/blob/dev/.github/workflows/agent-checks.yml)).
`dev` also requires `PR evidence` from the same workflow; it is skipped on the
`dev` to `main` release pull request. `No DO NOT MERGE label` fails while the pull request has the `DO NOT MERGE`
label and passes again when the label is removed, so the label blocks a
merge into either branch. A required check is matched by name: after
renaming a CI job or changing the test matrix, update both JSON files and
apply them again, or pull requests wait for a check that never reports.

Notes:

- **No required approvals.** gomcp has a single maintainer, and GitHub does
  not let authors approve their own pull requests. When a second maintainer
  joins, raise `required_approving_review_count` (and consider
  `require_last_push_approval`) in both branch rulesets. Both already set
  `require_extra_approval_for_unattributed_changes` (GitHub's default): once
  approvals are required, a Copilot pull request not attributed to a person
  needs one more. It has no effect while no approvals are required.
- **Signed commits on main only.** `main` requires signed commits; `dev`
  and feature branches do not. GitHub signs the commits it creates when
  merging pull requests.
- **No bypass.** No one, admins included, can push to `dev` or `main`
  directly or merge without the checks, or delete or move a release tag. An
  admin can still edit or disable a ruleset, which the audit log records.
  The one exception is creating a `v*` tag (`release-tag-creation`), which
  admins and deploy keys may do and nobody else.
- **Pull requests from forks.** CI runs on pull requests from forks with a
  read-only token and no secrets. `release-pr.yml` uses
  `pull_request_target` so that a pull request cannot change its own source
  check; it never checks out or runs the pull request's code.

### Applying the rules

With the GitHub CLI, signed in as a repository admin:

```sh
.github/rulesets/apply.sh            # or: .github/rulesets/apply.sh OWNER/REPO
```

The script creates `dev` from `main` if it does not exist and makes it the
default branch; allows squash merges and merge commits but not rebase
merges; turns on auto-merge, "update branch" and deleting merged branches;
uses the pull request title and description as the merge commit message;
creates the `DO NOT MERGE` and `skip-changelog` labels; and creates or
updates the five rulesets. It is safe to run again after changing a JSON
file, and **must** be run again by an admin after a ruleset file changes:
GitHub only enforces what was last applied. Without the CLI, import each
file under Settings → Rules → Rulesets → New ruleset → Import a ruleset.

Also turn on release immutability (Settings → General → Releases) so a
published release and its assets cannot be changed.

## Versioning

Releases follow [Semantic Versioning](https://semver.org) as tags
`vMAJOR.MINOR.PATCH` on `main`. Before 1.0.0, a minor release may change
flags, tool names or the audit schema (the release notes say how to
upgrade); patch releases only fix. `gomcp version` prints the version,
commit and build date stamped into the binary. Local builds (`make build`)
use `git describe`.

A `v*` tag is permanent: tags cannot be deleted or moved, and once anyone
asks the Go module proxy for that version, `proxy.golang.org` and
`sum.golang.org` record it for good (`go install …@latest` picks the highest
one).

## Audit migration review

For a shared PostgreSQL table, check how long each migration holds its strongest lock.
Keep a short schema change separate from a long index build. For a concurrent index,
plan for interrupted builds and invalid indexes before retrying. Document a maintenance
window for any upgrade that blocks audit traffic. Preserve migrations that have shipped.

## Archive contents

`make dist` includes `THIRD_PARTY_NOTICES` alongside `LICENSE` in every ZIP and tarball.
`scripts/notices.sh` uses the target platform to list linked modules and collects their
license and notice files along with the Go toolchain license. Review notices when updating
dependencies, especially for additional licenses embedded below module roots.

## Cutting a release

Before opening the release PR, check the `go` directive in `go.mod` against Go security
releases for the standard library packages gomcp uses. If a fix requires a newer patch,
raise the minimum on `dev` and update the README build instructions. Run `govulncheck ./...`
with that minimum toolchain. CI and release builds read the version from `go.mod`, and the
same minimum applies to `go install` from source.

1. Open a pull request from `dev` into `main` titled `Release vX.Y.Z`, with
   the `skip-changelog` label. Describe what changed since the previous tag
   and any upgrade steps. Once the checks pass, merge it (merge commit).
2. As a repository admin, tag `main`'s new head and push the tag:

   ```sh
   git fetch origin && git checkout --detach origin/main
   git tag -a vX.Y.Z -m "gomcp vX.Y.Z" && git push origin vX.Y.Z
   ```

3. The [Release workflow](https://github.com/seanmmitchell/gomcp/blob/dev/.github/workflows/release.yml) checks that the
   tagged commit is on `main`, runs the tests, cross-builds the archives for
   every platform in the Makefile without any cache, attests the archives listed in
   `dist/SHA256SUMS` using GitHub Actions build provenance, and publishes them with
   `SHA256SUMS` and notes generated from the merged pull requests, grouped
   by label ([`.github/release.yml`](https://github.com/seanmmitchell/gomcp/blob/dev/.github/release.yml)).
