# Working on gomcp

See [CLAUDE.md](CLAUDE.md) for repository conventions, build checks and branch rules.

When changing behavior, check the [application specification](docs/application.md) and the
[specifications for the affected tools](docs/tools/). Update them in the same PR when a
caller or operator would observe a change, including new arguments, defaults, output,
errors or configuration. Check tools that share the changed behavior, such as job launchers
and readers. Update the [README](README.md) when its tool index, examples or setup
instructions would lead someone to expect the old behavior.

Before opening the PR, run `go test ./internal/tools -run '^TestReadmeToolDescriptions$' -count=1`
to check the README descriptions and spec argument tables against the MCP catalog. Check
examples and result descriptions against the implementation and its tests.
