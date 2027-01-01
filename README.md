# Crane

A crane lifts heavy loads to the sky - not in one jerk, but slowly, a few meters at a time, with the load safe at every height.

Crane does the same for open-source PHP projects. Big, popular codebases are heavy loads. They already use [Rector](https://getrector.com), are active, and have room to rise to a higher code quality standard.

Maintainers rarely have time to lift their code themselves - they are busy with issues, features and releases. Crane helps them: it does the lifting work and sends it as ready-to-merge pull-requests, so the whole open-source ecosystem rises with it.

## How the lift works

- **The load** - popular open-source PHP projects, listed in [`projects.json`](projects.json)
- **The height** - how much of Rector each project already uses, measured as a 0-10 usage score
- **The lift** - one small, focused pull-request at a time: one level raised by a few points, one prepared set added, or one skipped rule removed
- **The trust** - how well the project takes the lifts, measured as a 0-20 karma: more merged pull-requests and faster merges, higher karma
- **Safe at every height** - each step passes the project's own Rector, coding standard and tests, so maintainers can merge it without fear

No big-bang upgrades. Small steps that keep the load steady, until the project reaches the top.

## Which projects

Popular PHP projects (300+ stars) with active development (50+ merged pull-requests a month), with or without Rector, except a few where our pull-requests are not the right fit - they support older PHP versions, or have different contribution rules or priorities. Every project we open a pull-request to is listed too, whatever its size. Each gets a 0-10 Rector usage score - lower score, more room to lift.

## Karma

Each project earns karma 0-20 from the pull-requests it merged: 1 per 2 merged, up to 15; with 10+ merged, +5 when half of them merge within 1 day, +3 within 3 days, +1 within 7 days; -3 when they typically take over 14 days. It is shown in `./crane serve`.

Low karma means a new or slow relationship, so the lift starts gently: at karma 0-5 only 1-2 small pull-requests at first, and never 5 or more open at once. As they get merged, karma grows and so can the pace.

Data in [`projects.json`](projects.json), source files in [`snapshots`](snapshots).

## Commands

```bash
# build and start the local page in one step, same as make build + ./crane serve
./run.sh

make build

# local clones and how many of my pull-requests to each are still open
./crane repos

# 30 projects with the most errors ignored in the PHPStan baseline, their PHPStan level and extensions, read from the local clones
./crane baselines

# active PHP repositories not yet listed: 500+ stars, 30+ merged pull-requests in 30 days
./crane discover --stars 500 --merged 30

# PHP repositories whose CI keeps Xdebug on in jobs that collect no coverage, so "coverage: none" speeds them up; 1000+ stars, top 50
./crane xdebug --stars 1000 --limit 50
./crane xdebug --stars 100 --minutes 10

# rebase open pull-requests of an author (TomasVotruba by default) on their target branch on GitHub, skip conflicts and no-rebase projects, show progress, list results by project; PHPMailer is rebased in the local clone, to keep its commits signed
./crane rebase-prs

# pull-requests as JSON, one file per project, published every 2 hours to the "data" branch for getrector.com/open-source-crane
./crane export

# projects and my pull-requests in the browser, on http://127.0.0.1:8090; agents and curl get JSON there
# worktrees of the clones are removed once their pull-request is merged, the branch stays
# the homepage suggests next pull-requests from a daily rustor scan of the clones, first ones for new projects and easy steps first; "Prepare PR" starts an agent that pushes the branch and opens the form of the new pull-request in Chrome
# "Add Rector" on the homepage lists projects that merged many of my pull-requests, but do not use Rector yet
./crane serve

# my pull-requests to listed projects, extra search qualifiers pass through
go run ./cmd/my-prs is:open

# create or update one issue per project, with merged pull-requests out of all in the title
go run ./cmd/my-prs -issues
```

## Progress

Each project with pull-requests has its own [issue](https://github.com/TomasVotruba/crane/issues). The title shows how many are merged out of all merged and open ones, e.g. `craftcms/cms - 30/33`. Issues are updated every few minutes, so merged pull-requests show up on their own.

All read from the GitHub GraphQL search, with `GITHUB_TOKEN` or the `gh` login.
