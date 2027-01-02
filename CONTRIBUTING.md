# Contributing

Search GitHub Issues, milestones and open pull requests first. Continue existing
work where possible. Agree on one verifiable outcome and link its dependencies.
Use English for code, identifiers, filenames, examples and GitHub discussions.

Branch from current `main` with a focused name such as `docs/getting-started`.
Use Conventional Commits and a matching PR title. Include `Closes #N`, test
results and any compatibility effects. Keep secrets out of fixtures and reports.
Maintainers use Squash and Merge and remove merged branches. Releases follow
Semantic Versioning.

## Documentation

Update `docs/en/` and `docs/pt-BR/` together, including moves and deletions.
Use identical English paths, heading levels and fenced examples. Put a stable
anchor such as `<a id="overview"></a>` on its own line immediately before
each Markdown heading starting with `#`. Use relative Markdown links and link to
explicit IDs. Keep examples in English. Read both versions for equivalent
meaning before checking the translation box in the PR.

## Local checks

From the repository root with Git, the latest Go 1.26 patch, Python 3.12 and a current
`origin/main`, stage new files and run the checks below. The smoke test
requires Docker Compose v2 with `--wait`. Use the [run guide](docs/en/index.md)
to try a payment or run the service with external dependencies.
The [versioned build](docs/en/release.md) checks committed files only.
Repeat it on the final candidate commit.

```sh
gofmt -l cmd internal
go vet ./...
go build ./...
go test -race -cover ./...
python3 scripts/smoke.py
python3 -B scripts/postgresql.py
python3 -B scripts/redis_replay.py
python3 -B scripts/redis_reports.py
python3 -B scripts/rabbitmq.py
gofmt -l s3fixture
(cd s3fixture && go mod tidy -diff && go mod verify && go vet -tags=s3profile ./... && go test -race -cover ./...)
python3 -B scripts/s3.py
python3 -B scripts/build_image.py v0.1.0 --revision "$(git rev-parse HEAD)"
python3 -B -m unittest discover -s scripts -p 'test_*.py'
python3 scripts/check_docs.py --base origin/main
```

The documentation checker compares tracked changes from the common ancestor and validates
the current trees, section IDs, fenced blocks and local Markdown links.
Omit `--base` for a structural check without Git history. Neither mode checks
the meaning of translated prose.
