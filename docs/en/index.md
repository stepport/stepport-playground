<a id="overview"></a>
# StepPort Playground

The Playground is a planned Go service for testing payment flows over HTTP.
It will keep data in memory and call simulated customer, bank and notification
services. It will have its own tests and versions, with no StepPort dependency.

<a id="boundary"></a>
## Decide where to add a test

A test that a missing customer prevents a bank call belongs with the service
here. A test that a Gherkin step can detect that missing call belongs in
[StepPort Go](https://github.com/stepport/stepport-go), which will select
a specific Playground revision. Agree on the observable HTTP behavior in
[GitHub Issues](https://github.com/stepport/stepport-playground/issues)
before changing that contract.

<a id="checks"></a>
## Check a contribution

There is no server to run or image to pull yet. With Git and Python 3.12,
run these checks from the repository root after staging new files. Update
`origin/main` first.

```sh
python3 -B -m unittest discover -s scripts -p 'test_*.py'
python3 scripts/check_docs.py --base origin/main
```

Follow the [contribution guide](../../CONTRIBUTING.md) and review both
translations for meaning before submitting a pull request.
