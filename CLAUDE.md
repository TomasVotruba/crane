# CLAUDE.md

## Project

List of popular PHP projects that use Rector and have room to raise it. The work: open small pull-requests in those projects that raise their Rector usage.

- `projects.json` - the data, one object per project. Keys are documented in `README.md`.
- `snapshots/<owner>/<repo>/` - full copy of `composer.json` and `rector.php` at the measured commit.
- `README.md` - human-facing description, score formula, selection rules.

## Editing the data

- Keep `projects.json` valid JSON, 4-space indent, one object per project.
- Keep the order: projects on Rector 2.x first, projects locked on Rector 1.x last.
- When a key is added, removed or its meaning changes, update the table in `README.md` in the same commit.
- When the selection rules or the score formula change, update `README.md` too.
- Never edit files in `snapshots/` by hand. They are exact copies from the project at `snapshot.commit`.
- When a project is measured again, update its `snapshot` block, replace both snapshot files and recompute its values in the same commit.
- Do not guess values. Read them from the project's root `composer.json`, `composer.lock` and `rector.php`. Use `null` when the value is not there.

## Pull-requests to listed projects

- One small step per pull-request: one level raised by a few points, one prepared set, or one skipped rule removed.
- Read the project's contributing guide and CI setup first. Run the project's own Rector, coding standard and tests before pushing.
- Do not change the Rector version or unrelated code in the same pull-request.
- Use short dashes, never long ones.
