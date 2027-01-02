# Extending the `hcp` CLI with Plugins

The `hcp` CLI supports plugins in the same way as `git` and `kubectl`. If you
run a subcommand that is not built into `hcp`, it looks for an executable named
`hcp-<subcommand>` and runs that instead, passing along the remaining
arguments.

```
hcp from-hub create aws --name example ...
# runs: hcp-from-hub create aws --name example ...
```

This lets commands with their own owners and release cadence ship as separate
binaries, while users still run them as `hcp <subcommand>`.

## How plugins are found

When `hcp <name> [args...]` is run:

1. If `<name>` is a built-in command (`create`, `destroy`, `version`, `help`,
   `completion`), the built-in command runs. Plugins cannot override built-in
   commands.
2. If not, `hcp` looks for an executable named `hcp-<name>`:
    1. first in the directory that holds the `hcp` binary (after symlinks
       are resolved), so plugins shipped in the same archive as `hcp` take
       precedence,
    2. then in each directory in `$PATH`.
3. If it finds one, `hcp` runs it with the remaining arguments and the current
   environment. On Linux and macOS the plugin replaces the `hcp` process. On
   Windows, `hcp` runs the plugin as a child process and exits with the plugin's
   exit code.
4. If it finds none, `hcp` behaves as it does for any other unknown command.

Plugin names must start with a letter or digit and contain only letters,
digits, `-`, and `_`. Only the first argument is matched: `hcp foo bar` runs
`hcp-foo bar`, never `hcp-foo-bar`. On Windows, the executable needs an
extension listed in `PATHEXT`, for example `hcp-from-hub.exe`.

## Plugins shipped with `hcp`

The `hcp` archives served by the multicluster engine CLI download image include
these plugins next to the `hcp` binary. Extract the whole archive into a
directory on your `$PATH`:

```shell
tar -xzf hcp-linux-amd64.tar.gz -C ~/.local/bin
```

| Plugin | Command | Documentation |
|---|---|---|
| `hcp-from-hub` | `hcp from-hub` | [Managing from Hub](from-hub-cli.md) |

## Writing a plugin

A plugin is any executable named `hcp-<name>`. Plugins that live in the
HyperShift repository go under `contrib/hcp-plugins/hcp-<name>/` with a
`main` package and an `OWNERS` file listing the people who maintain them.
Living under `contrib/` keeps changes that only touch plugin code from
triggering the e2e pipelines, which CLI-only code cannot affect.
`make product-cli` and `make product-cli-release` build every
`contrib/hcp-plugins/hcp-*` directory automatically, and `Containerfile.cli`
packages every `hcp-*` binary into the per-platform archives next to `hcp`.

Because users run the plugin as `hcp <name>`, set the cobra display name on the
plugin's root command so that help and usage text show `hcp <name>` instead of
the binary name:

```go
cmd := &cobra.Command{
	Use: "hcp-from-hub",
	Annotations: map[string]string{
		cobra.CommandDisplayNameAnnotation: "hcp from-hub",
	},
}
```
