# StepPort Playground

Build an independent Go payments service for reproducible HTTP component tests.
Read the [English guide](docs/en/index.md) and its
[Portuguese counterpart](docs/pt-BR/index.md). Coordinate the contract with
[StepPort Go scenarios](https://github.com/stepport/stepport-go/tree/main/acceptance/features).

- Never import StepPort. Keep framework acceptance tests in stepport-go.
  Prefer net/http, in-memory state, controlled isolation and scoped test resets.
  Simulate customer, bank and notification services externally.
- Verify the service independently, including failures and forbidden calls.
  Avoid shared test data and unbounded retries. Redact credentials.
- Version the HTTP contract and service independently. Coordinate breaking
  changes with stepport-go, which pins a revision. Keep a local build path
  before publishing any ghcr.io/stepport/stepport-playground image.
  Read [image checks](docs/en/release.md) and run the build-only check on the
  committed candidate. Never enable publishing or create tags without approval.

## Before each task

1. Read this file and [CONTRIBUTING.md](CONTRIBUTING.md). Check the remote,
   `git status -sb`, `git branch -avv`, recent commits and existing changes.
2. Check open PRs, GitHub Issues and the active milestone here. Follow linked
   dependencies across repositories. Resume work in progress first, then
   select the next unblocked issue. Check for duplicates before creating
   anything. Keep backlog and handoffs on GitHub.
3. Preserve others' edits. Use a focused GitHub Flow branch off current
   `main`, Conventional Commits and English for all technical work.

## Before handoff

- Update affected contracts, tests and examples. Mirror paths and meaning
  across both docs trees in the same PR. Explicitly review translations.
- Use the latest Go 1.26 patch, Git and Python 3.12 from the repository root. Stage new
  files and refresh origin/main. Keep the local build independent of GHCR.
  See the [run guide](docs/en/index.md#run) for environment variables.
  Use `docker compose up --build --wait` for interactive runs. The smoke
  test creates and removes its own Compose project.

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

- Open or update the PR with `Closes #N`, checks and compatibility impact.
  Follow SemVer. Use squash merges and delete merged branches.
- The maintainer authorizes agents to review and merge dependency-only PRs
  opened by GitHub Dependabot (`dependabot[bot]`, user ID `49699333`) from
  this repository into `main`. Check the full diff, compatibility, pins and
  security. Require passing CI on the reviewed head, recheck after updates,
  merge that exact SHA and verify CI on main. Leave risky changes open.
- Never bypass branch rules. Direct pushes to main, other merges, releases
  and publication require separate explicit maintainer authorization.
- If interrupted, record completed work, tests, blockers and the next action
  on the existing issue or PR so another contributor can resume.
