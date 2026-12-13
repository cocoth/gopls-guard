# gopls-guard

`gopls-guard` is a Go architecture-boundary checker that runs as a `gopls` language-server proxy. It helps teams keep module and layer dependencies within the boundaries defined in a workspace-level `goarch.json`.

The project provides two ways to use the same rules:

- **Editor mode:** run the guard in front of the real `gopls` server. Violations appear as editor diagnostics, and disallowed cross-module imports are removed from completion results.
- **Command-line mode:** scan Go files in a workspace and exit with an error if any rule is violated.

The guard does not rewrite source code. It reports dependency violations so developers can fix them in their project.

## Background

As Go projects grow, package boundaries can become difficult to maintain. For example, one feature module may start importing another module's implementation details, or a domain layer may acquire dependencies on a database or web framework.

`gopls-guard` checks these relationships using rules stored in `goarch.json`. The rules are workspace-specific, so the same guard binary can be used by multiple projects with different architectures.

## Requirements

- Go **1.27.4** or later, as specified by [`go.mod`](./go.mod).
- The real `gopls` executable for editor/LSP mode.
- `make` is optional, but is used by the build and development commands below.

The guard starts the real `gopls` process as a child process. It searches for it in this order:

1. The `GOPLS_REAL_PATH` environment variable, if set.
2. `PATH`.
3. `$HOME/go/bin/gopls` (or `gopls.exe` on Windows).

Install `gopls` using the [official Go tools instructions](https://go.dev/gopls/). If the executable is not on `PATH`, set `GOPLS_REAL_PATH` to its absolute path.

## Install

### Build from source

```sh
git clone https://github.com/cocoth/gopls-guard.git
cd gopls-guard
make build
```

The binary is written to `build/gopls-guard`. `make build` embeds a version derived from Git tags and the current revision. Check the build with:

```sh
./build/gopls-guard --version
```

To provide an explicit version:

```sh
VERSION=v1.2.3 make build
VERSION=v1.2.3 make version-check
```

### Install a tagged version with `go install`

Use a version suffix so Go records the selected module release in the installed binary's build information:

```sh
go install -ldflags="-s -w" github.com/cocoth/gopls-guard@latest
gopls-guard --version
```

For a reproducible installation, replace `@latest` with a specific tag, such as `@v0.1.0`. The version command reports that module version unless an explicit linker version overrides it. A local `go build` without version linker flags or a tagged module version reports the fallback `dev`.

### Download a release

Release binaries are published on the project's [GitHub Releases](https://github.com/cocoth/gopls-guard/releases) page. The release workflow currently cross-compiles Linux amd64/arm64, macOS arm64, and Windows amd64 binaries, and publishes SHA-256 checksums.

Download the binary that matches your operating system and CPU architecture, along with `checksums.txt`. On Linux, for example:

```sh
sha256sum -c checksums.txt
chmod +x gopls-guard-linux-amd64
mkdir -p "$HOME/.local/bin"
install -m 755 gopls-guard-linux-amd64 "$HOME/.local/bin/gopls-guard"
gopls-guard --version
```

For macOS, use `gopls-guard-darwin-arm64`; on Windows, use `gopls-guard-windows-amd64.exe`. Ensure the installed binary's directory is on `PATH`.

## Configure `goarch.json`

Create `goarch.json` in the root of the project/workspace being checked. The repository includes an example at [`goarch.json`](./goarch.json). A typical configuration looks like this:

```json
{
  "modulePath": "github.com/your-org/your-project",
  "modulesDir": "internal/modules",
  "publicSubpackages": [
    "contract"
  ],
  "layerRules": [
    {
      "name": "pure-core-layers",
      "files": [
        "internal/modules/*/domain/**",
        "internal/modules/*/app/**"
      ],
      "denyPrefixes": [
        "gorm.io/",
        "github.com/gin-gonic/gin"
      ],
      "message": "Domain and application layers must not depend on persistence or HTTP frameworks"
    }
  ]
}
```

### Fields

| Field | Type | Description |
|---|---|---|
| `modulePath` | string | Go module import path. If omitted or blank, the guard reads the `module` directive from the workspace's `go.mod`. |
| `modulesDir` | string | Path, relative to the workspace root, containing feature modules. Defaults to `internal/modules`. |
| `publicSubpackages` | string array | Subpackage names that other modules may import. For example, `contract` allows imports from `contract` and its descendants, such as `contract/dto`. |
| `layerRules` | array | Rules that prohibit imports from matching source files. |

Each `layerRules` entry has these fields:

| Field | Type | Description |
|---|---|---|
| `name` | string | Rule name, used in the default diagnostic message. |
| `files` | string array | Workspace-relative glob patterns selecting source files. |
| `denyPrefixes` | string array | Import paths to prohibit in the selected files. A prefix matches the exact import path and its subpackages. |
| `message` | string | Optional diagnostic text. If omitted or empty, a message is generated from the import path and rule name. |

In `files` patterns, `*` matches one path segment and `**` matches zero or more segments. For example, `internal/modules/*/domain/**` matches files below a module's `domain` directory.

### Module boundary behavior

When a source file is under `modulesDir/<module>/...`, imports of that same module are allowed. Imports into another module are allowed only through a subpackage listed in `publicSubpackages`; other cross-module imports produce a diagnostic. Layer rules are evaluated in addition to this module boundary check.

## Use from the command line

Run the check from the root of the target workspace:

```sh
/path/to/gopls-guard/build/gopls-guard --check
```

The command reads `goarch.json` from the current working directory, scans Go files, prints each violation with its file and position, and exits with status `1` if violations are found. It skips `.git`, `vendor`, `node_modules`, and `bin` directories. A missing or invalid configuration is reported as an error.

Other useful commands:

```sh
gopls-guard --help
gopls-guard --version
```

The version command also accepts `-version`.

## Use with VS Code

Configure the Go extension to start `gopls-guard` in place of `gopls`. Add the following to the workspace's `.vscode/settings.json`, adjusting the path to the built binary:

```json
{
  "go.alternateTools": {
    "gopls": "/absolute/path/to/gopls-guard/build/gopls-guard"
  }
}
```

Make sure the VS Code process can find the real `gopls`. If necessary, launch VS Code with `GOPLS_REAL_PATH` set:

```sh
GOPLS_REAL_PATH="$(command -v gopls)" code .
```

Open the project root containing `goarch.json` as the VS Code workspace. The proxy uses the workspace root sent during LSP initialization. In a multi-root workspace, the first workspace folder is used.

When `goarch.json` is saved, the guard watches the workspace directory, reloads the rules, and re-evaluates open Go documents. This normally takes only a short debounce interval; neither the language server nor the VS Code window needs to be restarted. If the file contains invalid JSON, the last valid rules remain active and the error is written to the language-server log; save a valid configuration to apply it.

## Development

Run the project checks from the repository root:

```sh
make test-pkg       # race-enabled Go tests
make vet            # go vet
make arch-check     # check this repository against its goarch.json
make build          # build the executable
make version-check  # verify the version embedded in OUT
```

Additional Makefile targets include `test-fn`, `cover`, `cover-html`, `fuzz`, and `clean`. Use `make help` to list documented targets.

## Releases

The GitHub Actions workflow runs on version tags matching `vMAJOR.MINOR.PATCH`. It runs `make vet` and the race-enabled tests, cross-compiles the release binaries with the tag embedded as the version, verifies the Linux amd64 binary reports that version, generates checksums, and publishes the assets as a GitHub Release.

## License

This project is licensed under the Apache License, Version 2.0. See the [`LICENSE`](./LICENSE) file for the full license text.
