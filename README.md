# Crane

A crane lifts heavy loads to the sky - not in one jerk, but slowly, a few meters at a time, with the load safe at every height.

Crane does the same for open-source PHP projects. Big, popular codebases are heavy loads. They already use [Rector](https://getrector.com), are active, and have room to rise to a higher code quality standard.

Maintainers rarely have time to lift their code themselves - they are busy with issues, features and releases. Crane helps them: it does the lifting work and sends it as ready-to-merge pull-requests, so the whole open-source ecosystem rises with it.

## How the lift works

- **The load** - popular open-source PHP projects, listed in [`projects.json`](projects.json)
- **The height** - how much of Rector each project already uses, measured as the usage score below
- **The lift** - one small, focused pull-request at a time: one level raised by a few points, one prepared set added, or one skipped rule removed
- **Safe at every height** - each step passes the project's own Rector, coding standard and tests, so maintainers can merge it without fear

No big-bang upgrades. Small steps that keep the load steady, until the project reaches the top.

## Usage score

Rough measure of how much of Rector a project uses. Low score = more room to raise.

- +1 PHP sets enabled
- +1 per prepared set
- +1 per level above 0
- +0.5 per other explicit set (max 3)
- +0.5 each for composer-based sets, attributes sets, import names
- +0.2 per single rule (max 2)

Rounded, capped at 10. Skipped rules do not lower the score.

## How the list was built

1. PHP repositories with 1500+ stars, pushed since 2026-09
2. kept those with `rector.php` in the repository root
3. kept those with 1000+ stars and 30+ merged pull-requests in the last 30 days
4. projects locked on Rector 1.x are listed last

## Snapshots

The [`snapshots`](snapshots) directory holds the full `composer.json` and `rector.php` of every project, as they were at `snapshot.commit`:

```
snapshots/<owner>/<repo>/composer.json
snapshots/<owner>/<repo>/rector.php
```

These files are unmodified copies and belong to their projects. They are here only to keep the measurement reproducible.

The config is parsed from root `rector.php` only. Sets loaded through custom set providers or included config files are not counted.
