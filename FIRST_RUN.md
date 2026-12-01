# First-Run and Subsequent-Run Behavior

## Overview

Decimal-niner separates its immutable release assets from editable user files. The executable uses the first-run initialization package to select configuration and resource locations before starting the dashboard or application services.

## First-run detection

A launch is classified as a first run when all of the following are true:

1. No `-config` flag was supplied.
2. `D9_CONFIG_PATH` is not set.
3. The executable is not running from a source checkout containing both `config.yaml` and `resources/`.
4. The resolved OS user configuration file does not exist.

The existing user config path is `<configDir>/decimal-niner/config.yaml`.

- Linux: `~/.config/decimal-niner/config.yaml`
- macOS: `~/Library/Application Support/decimal-niner/config.yaml`
- Windows: `%APPDATA%\decimal-niner\config.yaml`

The resources directory is resolved separately:

- Linux: `~/.local/share/decimal-niner/resources`
- macOS: `~/Library/Application Support/decimal-niner/resources`
- Windows: `%LOCALAPPDATA%\decimal-niner\resources`

Linux honors `XDG_CONFIG_HOME` and `XDG_DATA_HOME`. Windows honors `LOCALAPPDATA` and `APPDATA` for their respective data locations.

## Source-checkout behavior

When the working directory contains both `config.yaml` and `resources/`, the application uses those files directly. This preserves the normal developer workflow and does not treat development starts as first runs.

The source-checkout and explicit-file modes are intended to remain mutable and convenient. They do not create or manage copies in OS user-data directories.

## What happens on first run

When the OS user config file is missing, the application:

1. Creates the resolved configuration and resources directories.
2. Searches for `default-config/config.yaml` and `default-config/resources/`.
3. Copies the default configuration to the user configuration directory if it does not exist.
4. Rewrites `d9.resources_path` to the resolved user resources directory.
5. Rewrites `atc.airlines_file` to the copied `airlines.json` file when the default config contains `resources/airlines.json`.
6. Copies packaged resource files into the user resources directory.
7. Sets `Paths.FirstRun = true` and logs the created config path.

If no packaged default config is found, the application writes a minimal config with:

- `d9.resources_path`
- `d9.logging_level`
- `d9.traffic_engine`
- `d9.auto_start_traffic_engine`
- `d9.auto_open_ui_in_browser`

The first-run config does not imply that the traffic engine should start. The default `d9.auto_start_traffic_engine` value controls dashboard autostart. The first-run UI remains available even if required X-Plane paths have not yet been configured.

## What happens on subsequent runs

A subsequent run has no `Paths.FirstRun` marker:

1. The existing OS user config file is used unchanged.
2. Packaged resources are merged into the user resources directory, but existing files are not overwritten.
3. The dashboard reads the existing configuration.
4. Autostart behavior is taken from `d9.auto_start_traffic_engine`.
5. Browser launch behavior is taken from `d9.auto_open_ui_in_browser`, unless `-no-open-browser` is supplied.

Subsequent runs do not reset resource or configuration changes made through the UI or directly on disk.

## Overrides

The resolution precedence is:

1. `-config <path>`
2. `D9_CONFIG_PATH`
3. Source checkout `config.yaml` plus `resources/`
4. OS user-data config and resources

For resources:

1. `D9_RESOURCES_PATH`
2. The resources location resolved by `appdata.Resolve`

Explicit config/resource modes:

- `-config` is resolved to an absolute path.
- `D9_CONFIG_PATH` is resolved to an absolute path.
- `D9_RESOURCES_PATH` is created if necessary.
- Explicit and environment-selected files are not replaced on later launches.

## Releases and upgrades

Each GoReleaser archive contains:

- The platform executable
- `default-config/config.yaml`
- `default-config/resources/`
- `web/`
- Release documentation

First launch copies these defaults into editable user locations. Application upgrades replace the executable/archive only; they do not replace existing user configuration or resources. Newly packaged resources may be added to the user resource directory, but files already present with the same name are preserved.

## Resetting to first-run defaults

To force first-run initialization, remove or move the OS user `config.yaml` and, optionally, move the user resources directory. The application then copies defaults again on the next launch.

Do not remove the entire resources directory if local custom resources should be preserved.
