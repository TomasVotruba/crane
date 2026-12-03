# CLAUDE.md

## Project

List of popular PHP projects that use Rector and have room to raise it. The work: open small pull-requests in those projects that raise their Rector usage.

- `projects.json` - the data, one object per project. Keys are documented below.
- `snapshots/<owner>/<repo>/` - full copy of `composer.json` and `rector.php` at the measured commit.
- `README.md` - human-facing description, metaphor, score formula, selection rules.

## Data

`projects.json` - 25 projects, snapshot from 2026-12-03.

| Key | Meaning |
|---|---|
| `repo`, `url` | GitHub repository |
| `snapshot.measured_at` | date of the measurement |
| `snapshot.branch`, `snapshot.commit`, `snapshot.commit_date` | default branch and its exact commit the values were read from |
| `snapshot.files` | directory with the full copy of `composer.json` and `rector.php` at that commit |
| `stars` | star count |
| `merged_prs_30d` | all merged pull-requests in the last 30 days (bots and maintainers included) |
| `min_php` | lowest PHP version from `require.php` in root `composer.json`; `null` if not defined there |
| `rector.constraint` | `rector/rector` constraint in root `composer.json`; `null` if Rector is installed another way |
| `rector.locked` | `rector/rector` version from `composer.lock`, if the lock file is committed |
| `rector.rector_laravel` | `driftingly/rector-laravel` is required |
| `usage_score` | 0-10, see "Usage score" in `README.md` |
| `config.php_sets` | `withPhpSets()` or `LevelSetList` target; `auto` = read from `composer.json` |
| `config.prepared_sets` | enabled `withPreparedSets()` flags |
| `config.levels` | `withTypeCoverageLevel()`, `withDeadCodeLevel()`, `withCodeQualityLevel()` values |
| `config.other_sets` | count of other explicit `*SetList::*` constants |
| `config.composer_based`, `config.attributes_sets`, `config.import_names` | matching `with*()` call is present |
| `config.rules` | count of single registered rules |
| `config.skipped_rules` | count of rules in skip |

## Editing the data

- Keep `projects.json` valid JSON, 4-space indent, one object per project.
- Keep the order: projects on Rector 2.x first, projects locked on Rector 1.x last.
- When a key is added, removed or its meaning changes, update the Data table above in the same commit.
- When the selection rules or the score formula change, update `README.md` too.
- Never edit files in `snapshots/` by hand. They are exact copies from the project at `snapshot.commit`.
- When a project is measured again, update its `snapshot` block, replace both snapshot files and recompute its values in the same commit.
- Do not guess values. Read them from the project's root `composer.json`, `composer.lock` and `rector.php`. Use `null` when the value is not there.

## Pull-requests to listed projects

- One small step per pull-request: one level raised by a few points, one prepared set, or one skipped rule removed.
- Read the project's contributing guide and CI setup first. Run the project's own Rector, coding standard and tests before pushing.
- Do not change the Rector version or unrelated code in the same pull-request.
- Use short dashes, never long ones.
