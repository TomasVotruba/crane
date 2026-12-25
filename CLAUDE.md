# CLAUDE.md

## Project

List of popular PHP projects that use Rector and have room to raise it. The work: open small pull-requests in those projects that raise their Rector usage.

- `projects.json` - the data, one object per project. Keys are documented below.
- `snapshots/<owner>/<repo>/` - full copy of `composer.json` and `rector.php` at the measured commit.
- `README.md` - human-facing description and metaphor, kept short.
- `preferences.json` - per-project preferences from maintainers, keyed by repository; `skip_rules` lists Rector rules not to apply in pull-requests to that project, with the reason and its source, and optional `files` to skip the rule only there; `skip_packages` lists dependencies not to upgrade there, bundled copies included; `base_branch` names the branch pull-requests must target; `bc_break_branch` names the branch for BC breaking pull-requests, e.g. method signature changes; `no_new_dependencies` - do not add new dependencies, dev tools included; `no_bc_breaks` - do not add native types to public or protected methods of classes that are not final, as outside code overrides them; `no_rebase` - do not rebase or force-push open pull-requests, maintainers resolve conflicts on merge; `merge_only` - never rebase or force-push, resolve conflicts ourselves by merging the base `branch` into the pull-request branch; `no_new_prs` - do not open new pull-requests before the `until` month, already open ones can be finished.
- `cmd/crane`, `cmd/my-prs` - Go commands, see "Commands" below.

## Commands

All use the GitHub GraphQL search, authenticated with `GITHUB_TOKEN` or `gh auth token`, in batches of 10 repositories, 4 batches in parallel.

- `crane repos` - lists local clones in `/var/www/crane-repositories/<owner>/<repo>` with their current branch and count of my open pull-requests; marked `waiting` when any is open. Worktrees are skipped. `--dir` points to another clones directory.
- `crane discover` - lists PHP repositories (main language) not in `projects.json` and not excluded by hand, not forks, not archived, pushed in the last 30 days, with `--stars` (default 500) and `--merged` merged pull-requests in the last 30 days (default 30); most stars first. Searched by star ranges, as one search returns at most 1000 repositories.
- `crane export` - writes pull-requests to listed projects, created since 2026-12-03 (`mautic/mautic` since 2026-06-01, see `exportSinceByRepo` in `cmd/crane/export.go`, searched month by month as one search returns at most 1000), to one JSON file per project, e.g. `data/projects/laravel-framework.json`; projects without any pull-request have no file. Merged pull-requests have `added_types` - native property, return, param and closure types added minus removed, counted from the diff once and then reused from the previous export in the same directory. Projects with a merged pull-request have `type_coverage` - `typed` out of `total` properties, returns, params and closures in all PHP files except `vendor`, tests included, at `start` (base commit of the first merged pull-request) and `now` (head of the branch most merged pull-requests went to); measured from a shallow git fetch, only when the commit changes. They also have `tools` - `rector` and `phpstan` at the `now` commit, `null` when not used: `version` from `composer.lock`, or the `composer.json` constraint without a lock file, empty if unknown; `in_ci` when a CI file runs it, directly or through a composer script or a Makefile target. `phpstan` also has `level` from its config (root one, or the one CI passes with `-c`) and local includes, or `--level` in CI, empty if unknown; and `baseline` when the config includes one: `errors` ignored (sum of `count`), `fixable` - those with a Rector rule that fixes them, `fixability` 0-100 %, `fixes` - per PHPStan identifier its errors and Rector rules, from `rectorFixes` in `cmd/crane/phpstan.go` (old baselines without identifiers matched by message). `phpstan` also has `extensions` - direct dependencies that extend it, a-z: of the type `phpstan-extension` in `composer.lock`, or with `phpstan` or `larastan` in the name (`phpstanExtensions` in `cmd/crane/tools.go`); left out when there is none. And `dependencies` - direct ones from root `composer.json`, or the first subdirectory with it, measured by Composer with plugins and scripts off: `php` is the lowest supported PHP version, `total` their count, `median_age_days` the age of the used releases, `bumps` those with a newer stable version that still runs on that `php`, each checked on its own; used versions come from `composer.lock`, or the newest allowed ones without a lock file. `--output` points to another directory. The `export_pull_requests.yaml` workflow runs it every 2 hours and publishes the directory to the `data` branch, a single force-pushed commit. https://getrector.com/open-source-crane reads it from there, so keep the format. `pull-requests.json` holds all of them in one file, only until getrector.com reads the project files.
- `crane serve` - local page on http://127.0.0.1:8090, view only, with 3 tabs: "Overview" - the homepage, with numbers of the last 7 days compared to the 7 days before, pull-requests opened today compared to yesterday, in 2 columns of the same width: "New comment" (new comment, changes requested) and "Conflicts" (needs rebase, CI failing); together all pull-requests that need action - open ones with a conflict (not with `no_rebase`), failing CI (names of the failing checks are shown; coverage, SonarCloud, dependency audits and other reports that do not test the code are ignored, see `reportApps` and `reportChecks` in `cmd/crane/serve.go`), or a maintainer's review or comment newer than my last commit or reply; "Green" - open pull-requests that are not drafts and have passing CI, the same reports are ignored; "Projects" - all listed ones, sortable, with their pull-requests, preferences and karma (see "Pull-requests to listed projects"), Rector yes or no, PHPStan level, baseline errors and their Rector fixability from the export files on the `data` branch, all merged pull-requests and Packagist downloads in the last 30 days, and "CI run mins" - from the 10 newest successful GitHub Actions runs on pull-requests, each from its first job start to its last job end, so waiting for approval does not count; a commit takes as long as its longest run, the median of commits is shown (`cmd/crane/ci.go`), all read once a day into `~/.cache/crane/monthly.json` (no downloads for projects not on Packagist; `splitPackages` in `cmd/crane/monthly.go` names the main package of split ones). Below the suggestions of the homepage, above "Agent runs", are "Fat PHPStan baselines" - 10 projects with the most errors ignored in the PHPStan baseline, with their Rector fixability, PHPStan level and count of PHPStan extensions, read by the scan of the suggestions on the latest base branch (`baselines` in `cmd/crane/suggest.go`, `baselines` in `/data.json`). Same pull-requests as `my-prs`, kept in memory and in SQLite, `~/.cache/crane/crane.db` (`cmd/crane/store.go`); items that need action are grouped by project on the homepage, like GitHub notifications, the project with the most urgent item first; a ✓ on an item, or on its project to check the whole group, hides it there until its actions change, kept in the same database (`POST /checked`), agents still get all; the page shows the last data at once and refreshes those older than 5 minutes in the background, agents wait for the refresh. Below the columns are 2 tables of suggestions (`cmd/crane/suggest.go`), up to 10 rows each, the only part that is not view only - "Suggested first PRs" for projects without any pull-request of mine, the easiest step first, then the most stars, and "Suggested PRs" for the rest, those that merged my pull-request in the last 30 days first (`hungryDays`), then the highest karma, then the highest share of merged out of merged and closed pull-requests, then the fewest open that are not drafts, then the last merge: once a day the latest base branch of every project is scanned by rustor (`rustorSets` and the rules of `easySteps`, dry run with `--table`) in its clone in `/var/www/crane-repositories`; a missing clone is made first with `--depth 5`, not for paused projects - `base_branch` of the project or the default one, fetched from GitHub to `refs/crane/base` of the clone and written with an index of its own to `~/.cache/crane/scan/`, so the checkout, the index and the branches of the clone stay as they are; one after another, with 8 GB of memory at most (`prlimit`), into `~/.cache/crane/suggest.json`, together with the tools `detectTools` finds on that commit (`scanVersion` is raised when a scan finds more, older files are scanned again); no coding standard rules. Each project gets one next step, easy ones first: the first of `easySteps` with 30 or more files to change - dead `@param`, `@return` and `@var` docblocks (one pull-request, a commit per rule), useless comments, `void` on closures - then "PHPStan level 1 in CI" when PHPStan does not run in its CI or runs on level 0 (not without PHPStan in a `no_new_dependencies` project), then the Rector rule with the most changed files, 30 to 150; never rules in `neverSuggested`, in `skip_rules` of the project, or already prepared from here; paused projects and those with karma 0-5 and 2 open pull-requests are left out. "Prepare PR" (`POST /suggest`, only a suggestion that is listed now) starts `claude -p` with the prompt from `agentPrompt` in the directory of the server, up to 4 at once and one per project, its output goes to `~/.cache/crane/agents/` as one JSON event per line (`--output-format stream-json`). A click on the state of a run opens its progress under the row - what the agent said and one line per tool call, the last 300 lines from `GET /agent-log?id=<run>`, read again every 3 seconds while it runs; it opens on its own after "Prepare PR". The agent never opens the pull-request: it pushes the branch and ends with `PR-TITLE:`, `PR-BODY:` and `PR-LINK:` - the link to the form of a new pull-request (`/compare/<base>...<owner>:<branch>?expand=1`). The server adds the title and the description to the link (`agentResult`, the description only up to 6000 characters), so the form is filled in, opens it in Chrome and sends a desktop notification with `notify-send`, also when the run failed; without the link the run failed and the rule stays suggested. The title and the description are shown above the progress too. Every run is kept in the `agent_runs` table of `~/.cache/crane/crane.db` (repo, rule, status `running`, `done` or `failed`, times, link, title, body, log) and the last 20 are listed in "Agent runs", the last box of the homepage; `/data.json` has all in `agent_runs`. `--port` changes the port. After every change to the page or the server, run `make build`, restart `./crane serve` and refresh http://localhost:8090/ in Chrome. Agents get JSON on the same address, as they do not ask for `text/html`: `curl -s http://127.0.0.1:8090/` has pull-requests that need action (`needs rebase`, `CI failing`, `changes requested`, `new comment`) and projects for a next pull-request, `?repo=<owner>/<repo>` one project with all its pull-requests and preferences, `/data.json` everything, at once, so check its `updated_at`; `?fresh=1` reads GitHub again; `/wait?pr=<url>&pr=<url>` answers once CI of all the given pull-requests finished, closed or merged ones too, or a commit has no check 5 minutes after it was made, with `state`, `ci` (`success`, `failure`, `error`, `pending`, `none`), `commit` and `failed_checks`, a failed report from `reportApps` or `reportChecks` does not end the wait while other checks run, `finished` is `false` after 30 minutes - one batched GraphQL query a minute for all pull-requests any agent waits for (`cmd/crane/wait.go`). The page is `cmd/crane/serve.html`, embedded in the binary.
- `crane rebase-prs [author]` - rebases open pull-requests of the author, `TomasVotruba` by default, created since 2026-10-01 (`rebaseCreatedSince` in `cmd/crane/rebase.go`), on their target branch on GitHub, without a clone; pull-requests with a conflict, up-to-date ones, `no_rebase` and `merge_only` projects, codeigniter4 and phpunit (maintainer asked to stop updating pull-requests, https://github.com/sebastianbergmann/phpunit/pull/7267#issuecomment-8022211186) are skipped; commits behind are compared in GraphQL, 50 pull-requests in one query for 1 point, no REST calls; up-to-date ones are kept in `~/.cache/crane/rebase.json` with their head and base commits, and are not compared again until one of them changes; a progress bar while it runs, then each pull-request listed by project, `✓` rebased, `✗` conflict to rebase by hand, `=` up-to-date, `-` skipped, `!` failed.
- `go run ./cmd/my-prs` - lists my pull-requests to repositories in `projects.json`, created since 2026-12-03, plus open ones created in the last 3 weeks. Extra search qualifiers pass through, e.g. `go run ./cmd/my-prs is:open`. Responses are cached on disk for 10 minutes.
- `go run ./cmd/my-prs -issues` - keeps one issue per project in https://github.com/TomasVotruba/crane/issues, read fresh without the cache. The title shows merged out of all merged and open pull-requests, e.g. `craftcms/cms - 30/33`; closed ones are not counted. The body lists them, open first; those with conflicts are marked to rebase, and a project with all merged is marked "needs more PRs". Missing issues are created, only changed ones are updated. Issues are matched by the repository name at the start of the title, so do not rename them by hand. A crontab runs it every 3 minutes, so merged, closed and new pull-requests show up on their own.

`crane` is built with `urfave/cli/v3`, inspired by rectorphp/reco: `make build` then `./crane <command>`, or `go run ./cmd/crane <command>`. `make` formats and builds, `make test` runs Go tests. New commands go to `cmd/crane`, one file per command, and are listed here and in `README.md`.

## Data

`projects.json` - 124 projects, snapshot from 2026-12-04. Removed on 2026-12-17, with their snapshots: 11 with fewer than 30 merged pull-requests in 30 days, and 18 with fewer than 500 stars - `nextcloud/richdocuments` and `canyongbs/advisingapp` stay below 500 stars, as they have my pull-requests. Removed on 2026-12-18: `livewire/livewire` and `drush-ops/drush`, with 20 or fewer merged pull-requests in 30 days. Added on 2026-12-20 by hand: `doctrine/orm` and `doctrine/dbal`, with 20 or fewer merged pull-requests in 30 days, as they have my pull-requests. Added on 2026-12-22 by hand, as they have my merged pull-requests: `smithy-lang/smithy-php` with 4 stars, `danog/php-advanced-json-rpc` with 19 stars and 1 merged pull-request in 30 days, `kimai/kimai` with 45 merged pull-requests in 30 days, and `flarum/framework`, taken off the not listed ones. Removed on 2026-12-22: `PHP-CS-Fixer/PHP-CS-Fixer`, moved to the not listed ones. Removed on 2026-12-23: `phpstan/phpstan`, with its snapshot, moved to the not listed ones. Added on 2026-12-10 from `crane discover`, 16 are not measured yet, same as the 2 from doctrine and the 4 added on 2026-12-22: their `snapshot`, `usage_score` and `config` are `null`; `stars` and `merged_prs_30d` come from `crane discover`, `min_php` and `rector` from their default branch.

| Key | Meaning |
|---|---|
| `repo`, `url` | GitHub repository |
| `snapshot` | `null` when the project is not measured yet |
| `snapshot.measured_at` | date of the measurement |
| `snapshot.branch`, `snapshot.commit`, `snapshot.commit_date` | default branch and its exact commit the values were read from |
| `snapshot.files` | directory with the full copy of `composer.json` and `rector.php` at that commit, whichever exist; `null` if neither does |
| `stars` | star count |
| `merged_prs_30d` | all merged pull-requests in the last 30 days (bots and maintainers included) |
| `min_php` | lowest PHP version from `require.php` in root `composer.json`; `null` if not defined there |
| `rector` | `null` if the project has no root `rector.php` and no `rector/rector` in `composer.json` or `composer.lock` |
| `rector.constraint` | `rector/rector` constraint in root `composer.json`; `null` if Rector is installed another way |
| `rector.locked` | `rector/rector` version from `composer.lock`, if the lock file is committed |
| `rector.rector_laravel` | `driftingly/rector-laravel` is required |
| `usage_score` | 0-10, see "Usage score" below; 0 without root `rector.php`; `null` when not measured yet |
| `avoid` | optional; do not open new pull-requests there, with the `reason` and its `source`; already open ones can be finished |
| `config` | values parsed from root `rector.php`; `null` if there is none |
| `config.php_sets` | `withPhpSets()` or `LevelSetList` target; `auto` = read from `composer.json` |
| `config.prepared_sets` | enabled `withPreparedSets()` flags |
| `config.levels` | `withTypeCoverageLevel()`, `withDeadCodeLevel()`, `withCodeQualityLevel()` values |
| `config.other_sets` | count of other explicit `*SetList::*` constants |
| `config.composer_based`, `config.attributes_sets`, `config.import_names` | matching `with*()` call is present |
| `config.rules` | count of single registered rules |
| `config.skipped_rules` | count of rules in skip |

## Usage score

Rough measure of how much of Rector a project uses. Low score = more room to raise.

- +1 PHP sets enabled
- +1 per prepared set
- +1 per level above 0
- +0.5 per other explicit set (max 3)
- +0.5 each for composer-based sets, attributes sets, import names
- +0.2 per single rule (max 2)

Rounded, capped at 10. Skipped rules do not lower the score.

## Selection rules

1. PHP repositories (main language) with 300+ stars, not forks, not archived, pushed in the last 30 days
2. kept those with 50+ merged pull-requests in the last 30 days
3. Rector is not required - projects without it have the most room to raise
4. order: projects using Rector first, then projects without Rector, then projects locked on Rector 1.x; by stars within each group
5. not listed, never add back. These projects are great as they are, our pull-requests are just not the right fit for them now:
    - `MyIntervals/PHP-CSS-Parser` - supports PHP 7.2 and PHPUnit 8.5, so most of the rules do not apply yet
    - `firefly-iii/firefly-iii` - does not accept AI-assisted contributions, see https://docs.firefly-iii.org/explanation/contributing/#no-ai-contributions
    - `coollabsio/coolify` - pull-requests are open to maintainers only since 2026-12-09
    - `glpi-project/glpi` - maintainers prefer to make this kind of change themselves, with their own tooling
    - `dreeveapp/dreeve` - prefers an issue proposing a rule for its own config over tool-generated pull-requests
    - `chamilo/chamilo-lms` - has different priorities for code readability, see https://github.com/chamilo/chamilo-lms/pull/9759
    - `Cacti/cacti` - requires test coverage of every changed line, which is out of scope of small refactorings, see https://github.com/Cacti/cacti/pull/9484
    - `vufind-org/vufind` - uses an automated review process that does not fit many small pull-requests
    - `marko-php/marko` - prefers to agree on larger style changes in an issue first
    - `pixelfed/pixelfed` - maintainers did not have time to review our first pull-request within a week, see https://github.com/pixelfed/pixelfed/pull/8058
    - `MISP/MISP` - maintainers did not have time to review our first pull-requests, see https://github.com/MISP/MISP/pull/11386
    - `nextcloud/server` - our first pull-request was approved, but not merged within a week, see https://github.com/nextcloud/server/pull/67727
    - `OpenMage/magento-lts` - our first pull-request was approved, but not merged within a week, see https://github.com/OpenMage/magento-lts/pull/5944
    - `pestphp/pest` - our first pull-request was approved, but not merged within a week, see https://github.com/pestphp/pest/pull/2108
    - `invoiceninja/invoiceninja` - maintainers did not have time to respond to our first pull-requests, already open ones stay open, see https://github.com/invoiceninja/invoiceninja/pull/13581
    - `guzzle/guzzle` - do not contribute, never open new pull-requests there: not interested in small refactorings on 8.x or in tests; wants an issue first for 9.0, and php-cs-fixer rules across all guzzle projects, see https://github.com/guzzle/guzzle/pull/4253#issuecomment-7849364129
    - `symfony/symfony` - do not contribute, never open new pull-requests there: maintainers decline changes that touch many lines, as they make merging bug fixes up from older branches harder, see https://github.com/symfony/symfony/pull/69669#issuecomment-7835069010
    - `symfony/symfony-docs`, `symfony/ai`, `symfony/ux` - do not contribute, skipped together with `symfony/symfony`
    - `pimcore/pimcore` - every pull-request must link a tracking issue in `pimcore/platform-version`, which is too much for small refactorings, see https://github.com/pimcore/pimcore/pull/19871
    - `PHP-CS-Fixer/PHP-CS-Fixer` - do not contribute, never open new pull-requests there: too difficult to contribute, syntax cleanups touch many files and conflict with many open pull-requests, see https://github.com/PHP-CS-Fixer/PHP-CS-Fixer/pull/10092
    - `phpstan/phpstan` - needs more work than a Rector upgrade, not a fit for small pull-requests now

## Snapshots

`snapshots/<owner>/<repo>/composer.json` and `rector.php` - unmodified copies at `snapshot.commit`, owned by their projects, kept only to make the measurement reproducible.

The config is parsed from root `rector.php` only. Sets loaded through custom set providers or included config files are not counted.

## Editing the data

- Keep `projects.json` valid JSON, 4-space indent, one object per project.
- Keep the order from the selection rules: Rector users, then projects without Rector, then Rector 1.x; by stars within each group.
- When a key is added, removed or its meaning changes, update the Data table above in the same commit.
- When the selection rules or the score formula change, update the sections above and the short summary in `README.md`.
- Never edit files in `snapshots/` by hand. They are exact copies from the project at `snapshot.commit`.
- When a project is measured again, update its `snapshot` block, replace both snapshot files and recompute its values in the same commit.
- Do not guess values. Read them from the project's root `composer.json`, `composer.lock` and `rector.php`. Use `null` when the value is not there.

## Pull-requests to listed projects

- Read the project's entry in `preferences.json` first and never apply its skipped rules or upgrade its skipped packages.
- Wait for CI only with `curl -s "http://127.0.0.1:8090/wait?pr=<url>&pr=<url>"`, all pull-requests in one call; never poll GitHub with `gh pr checks --watch`, `gh run watch` or `sleep` loops around `gh` - they share the 5,000 calls an hour with every agent. Read the job log with `gh` only once `/wait` reports a failed check.
- Always check the CI of our open pull-requests. If Rector is failing there, apply the diff from its CI log to the code and push it right away, without asking. Do not run Rector locally.
- To rebase pull-requests, run `./crane rebase-prs` first - GitHub rebases every one behind its base branch without a clone, skipping conflicts, `no_rebase`, `merge_only`, codeigniter4 (needs SSH signed commits) and phpunit (maintainer asked to stop updating pull-requests). Rebase by hand only what it lists as `conflict` or `failed`. A `failed` with "without `workflow` scope" is not a conflict - run `gh auth refresh -s workflow` and the command again.

- Check the project's `karma` first (`curl -s "http://127.0.0.1:8090/?repo=<owner>/<repo>"`), 0-20: 0 without any merged pull-request, 1 per 2 merged, up to 15; with 10+ merged, a median merge within 1 day adds 5, within 3 days 3, within 7 days 1; over 14 days takes 3 (`projectKarma` in `cmd/crane/serve.go`). At karma 0-5 open only 1-2 small pull-requests at first, wait for them to merge, and never have 5 or more open there.
- One small step per pull-request: one level raised by a few points, one prepared set, or one skipped rule removed.
- Apply a single rule to the whole project in one pull-request. Never split one rule into more pull-requests by directory, file name or size, e.g. "bridges A-I" and "bridges J-Z".
- When a pull-request applies several rules, make one commit per rule, so the review can go commit by commit.
- Start the pull-request title with a `[category]`, e.g. `[php]`, `[tests]` or `[types]`.
- Read the project's contributing guide and CI setup first. Run the project's own Rector, coding standard and tests before pushing.
- Never run PHP Rector (`vendor/bin/rector`). Always run rustor (`/var/www/rustor`), the Rust port of Rector, with all wanted rules together. Split the result into commits per rule afterwards.
- Always pull the latest rustor and rebuild it before running: `git -C /var/www/rustor pull --ff-only`, then `cargo build --release` in `/var/www/rustor`.
- Never run the PHP version of ECS. Always pass `--blink`, the Go engine: `vendor/bin/ecs check --blink --fix`.
- Keep project clones in `/var/www/crane-repositories/<owner>/<repo>/`, one clone per project, reused across runs to save time. Never clone into a scratchpad or temp directory. Always clone with `--depth 5`. Before running rustor, update the clone to the latest base branch.
- Always build pull-requests on the latest version of the project: `git fetch origin <base>` and branch from `origin/<base>`, never from the local checkout or another pull-request branch. Fetch again right before pushing and rebase if the base moved. Fast projects, e.g. LibreSign, merge several pull-requests a day, our own ones too, so a branch made from a stale clone conflicts at once.
- When a rebase conflicts on lines a rule changed, take the base version of those files and run the rule again with rustor, instead of resolving hunk by hunk.
- Do not change the Rector version or unrelated code in the same pull-request.
- Every commit in every project is signed: global git config has SSH signing on (`gpg.format ssh`, `user.signingkey ~/.ssh/id_ed25519.pub`, `commit.gpgsign true`). Maintainers ask for it, e.g. https://github.com/PHPMailer/PHPMailer/pull/3437#issuecomment-8005011283. Rebases and amends must keep the signature.
- craftcms: all pull-requests target `6.x`, never `5.x` (`base_branch` in `preferences.json`); branch from `origin/6.x`. Never rebase open pull-requests onto `6.x` or force-push them - it restarts the CI each time; maintainers resolve minor conflicts in the final merge. This overrides the global rebase rule.
- FreshRSS: never rebase or force-push pull-requests. To update a branch or resolve conflicts, run `git merge edge` (latest upstream `edge`) and push normally. This overrides the global rebase rule.
- codeigniter4: every commit must be signed, always - new commits, amends, rebases and fixups too; the Carson `signed-commits` check fails otherwise. The clone has SSH signing set (`gpg.format ssh`, `user.signingkey ~/.ssh/id_ed25519.pub`, `commit.gpgsign true`); re-sign older commits with `git rebase --exec "git commit --amend --no-edit -S" <base>`. Before every push check each commit carries `BEGIN SSH SIGNATURE` in `git cat-file -p <sha>` (`%G?` shows `N` locally, no allowed signers file).
- nextcloud/richdocuments: every commit needs a DCO sign-off (`git commit -s`, or `git rebase --signoff <base>` for older commits) - the DCO check fails without it.
- shopware: after each push, read the report the GitHub Actions bot (Danger) posts on the pull-request and fix every fail and warning: ignored PHPStan errors in touched files - fix them and remove their entries from `phpstan-baseline.php`; missing release info - add an entry to `RELEASE_INFO-6.<minor>.md`.
- Use short dashes, never long ones.
