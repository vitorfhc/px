# px

## Commit messages

release-please reads each commit on main to pick px's next version, so every
commit message starts with a Conventional Commits type, with an optional
scope (`fix(mirror): …`). Pick the highest one the commit earns:

- `feat!:` or `fix!:` plus a `BREAKING CHANGE: <what breaks, how to adapt>`
  footer: existing use stops working. A command or flag is removed or
  renamed, output that agents parse changes shape, the `~/.px` layout or store
  changes without migration, or the extension needs a newer px. Major release.
- `feat:` a new command, flag or behaviour a user or agent can see. Minor release.
- `fix:` a bug fix. `perf:` and `revert:` count the same. Patch release.
- `docs:`, `test:`, `refactor:`, `build:`, `ci:`, `chore:` release nothing.
  The change waits for the next `fix` or `feat`.

The version in `cmd/px/main.go` and `extension/manifest.json` changes only in
release-please's release PR; merging that PR ships the release.
