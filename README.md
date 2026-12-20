# evict

**A cross-platform developer cache trimmer and retention policy checker for Linux and macOS.**

## The problem

Developer toolchains quietly consume tens of gigabytes of disk space. Build caches, module stores, package archives, container build layers, and system logs each live in a different directory, follow different retention rules (or none at all), and often rely on hardlinks that inflate naive size checks.

Over time, you end up running a dozen disconnected commands just to find out what filled your SSD—and you usually only discover missing limits (like `journald`, Docker BuildKit GC, or `SCCACHE_CACHE_SIZE`) after the disk is already full.

## What `evict` helps you do

- **Measure real cache usage** across common toolchains (`go-build`, `go-mod`, `zig`, `uv`, `mise`, `pnpm`, `npm`) with **hardlink deduplication** by `(dev, ino)` so tools like `uv` and `pnpm` aren't double-counted.
- **Evict stale files safely** using max-age and **LRU size caps** (based on last-access time on Linux and macOS), with `--dry-run` before deleting anything—or delegate to native commands (`uv cache prune`, `pnpm store prune`) when appropriate.
- **Audit retention policies** with `evict doctor`, warning when `docker` BuildKit GC, `journald` (Linux only), or any cache directory lacks or exceeds its limits.
- **Automate or script** with `--json` output on `status`, `run`, and `doctor`.
- **Inspect interactively** with `evict tui`, powered by [Limoni](https://github.com/thebanri/limoni).
- **Extend with TOML** by adding custom `[[target]]` directories and custom `[[check]]` rules—no recompilation needed.

## Screenshots

### CLI (`status` & `doctor`)

![evict status and doctor](docs/images/evict-status-doctor.png)

### Interactive TUI (`evict tui`)

![evict tui](docs/images/evict-tui.png)

## Installation

### Homebrew (macOS & Linux)

```sh
brew install --cask alexrios/tap/evict
```

### Install script (`curl`)

```sh
curl -fsSL https://raw.githubusercontent.com/alexrios/evict/main/install.sh | sh
```

Installs the static binary for Linux or macOS (`amd64`/`arm64`) to `~/.local/bin/evict` with SHA-256 verification. Override the directory or version with `EVICT_INSTALL_DIR` and `EVICT_VERSION`.

### From source

Requires Go 1.27+.

```sh
git clone https://github.com/alexrios/evict.git
cd evict
go build -o evict .
cp evict ~/.local/bin/
```

## Usage

### Inspect cache sizes

```sh
evict status
evict status --json
```

### Prune stale files

Always preview first with `--dry-run`:

```sh
evict run --dry-run
evict run
```

Override the maximum file age for all file-evicted targets:

```sh
evict run --max-age 336h --dry-run
```

Machine-readable output (native prune stdout is routed to `stderr` so `stdout` stays valid JSON):

```sh
evict run --dry-run --json
```

### Audit retention policies

```sh
evict doctor
evict doctor --fix
evict doctor --json
```

`evict doctor --fix` skips checks that are already `OK` and executes every suggested command (such as `uv cache prune` or `pnpm store prune`), reporting pass/fail for each.

`evict doctor` exits with code `1` when one or more warnings are found, making it easy to wire into scripts or periodic checks.

By default it checks:

- **`journald` (Linux only):** `SystemMaxUse` and `MaxRetentionSec` in `/etc/systemd/journald.conf` and `/etc/systemd/journald.conf.d/*.conf`.
- **`docker` (skipped if not installed):** `builder.gc.enabled` and `builder.gc.defaultKeepStorage` in `/etc/docker/daemon.json`.
- **All cache targets:** flags any directory exceeding its configured `max_size`.

For optional tools (like `sccache`, `flatpak`, `whisper`, or `Homebrew`), see the ready-to-use snippets in [`examples/`](examples/).

### Interactive TUI

```sh
evict tui
```

| Key | Action |
| :--- | :--- |
| `↑` / `↓` or `j` / `k` | Select a cache target |
| `d` | Dry-run prune for the selected target |
| `x` | Prune the selected target |
| `r` | Refresh cache sizes and doctor checks |
| `q` / `Esc` | Quit |

## Extending with TOML

Generate a starter configuration file at the OS-standard path:

- **Linux:** `~/.config/evict/config.toml`
- **macOS:** `~/Library/Application Support/evict/config.toml`

```sh
evict init
```

Any additional `*.toml` files placed in the same config directory (for example `~/.config/evict/sccache.toml` or `~/.config/evict/docker.toml`) are loaded and merged automatically after `config.toml` in alphabetical order. You can also pass a single file explicitly with `--config /path/to/config.toml`.

### `[[target]]` vs `[[check]]`

| | `[[target]]` | `[[check]]` |
| :--- | :--- | :--- |
| **Purpose** | Measure and prune a cache directory | Audit a system policy or condition |
| **Deletes files?** | Yes (`evict run` or `x` in the TUI) | No (read-only diagnostic) |
| **Shown in** | `status`, `run`, `doctor`, `tui` | `doctor`, `tui` |

### Example `config.toml`

`mode = "merge"` (default) extends or overrides built-in defaults. Use `mode = "replace"` to run only what is listed in your file.

```toml
mode = "merge"

# Override a built-in cache cap
[[target]]
name = "go-build"
category = "go"
max_age = "14d"
max_size = "5GiB"

# Add a custom cache directory
[[target]]
name = "whisper"
category = "ml"
path = "~/.cache/whisper"
max_age = "60d"
max_size = "2GiB"

# Add a custom macOS target using a native command
[[target]]
name = "brew"
category = "pkg"
os = "darwin"
path = "~/Library/Caches/Homebrew"
max_size = "2GiB"
prune_cmd = ["brew", "cleanup", "--prune=30"]

# Add a custom doctor check (warns when exit code != expect_exit)
[[check]]
name = "flatpak-unused"
type = "command"
os = "linux"
cmd = ["flatpak", "uninstall", "--unused", "--assumeno"]
expect_exit = 0
message = "check unused flatpak runtimes"
suggestion = "run: flatpak uninstall --unused"

# Check an environment variable
[[check]]
name = "my-tool-limit"
type = "env"
var = "MY_TOOL_CACHE_SIZE"
suggestion = 'export MY_TOOL_CACHE_SIZE="2G"'
```

Supported durations: Go durations (`720h`, `12h`) and days (`14d`, `30d`).  
Supported sizes: `B`, `K`/`KB`/`KiB`, `M`/`MB`/`MiB`, `G`/`GB`/`GiB`, `T`/`TB`/`TiB`.  
Supported `[[check]]` types: `journald`, `docker`, `env`, and `command`.  
Paths support `~` and environment variables (`$HOME`, `${XDG_CACHE_HOME}`).

## Scheduling periodic runs

### Linux (`systemd --user`)

`~/.config/systemd/user/evict.service`:

```ini
[Unit]
Description=Trim stale developer caches

[Service]
Type=oneshot
ExecStart=%h/.local/bin/evict run
```

`~/.config/systemd/user/evict.timer`:

```ini
[Unit]
Description=Weekly evict run

[Timer]
OnCalendar=weekly
Persistent=true

[Install]
WantedBy=timers.target
```

Enable it:

```sh
systemctl --user daemon-reload
systemctl --user enable --now evict.timer
```

### macOS (`launchd`)

Create a user LaunchAgent plist under `~/Library/LaunchAgents/` running `evict run` on a `StartCalendarInterval`, then load it with `launchctl load`.

## Using as a Go library

The core packages are exported under `github.com/alexrios/evict`:

- `github.com/alexrios/evict/paths` — OS-aware cache target definitions
- `github.com/alexrios/evict/cache` — hardlink-aware directory scanner and age/LRU pruner
- `github.com/alexrios/evict/config` — TOML loader with multi-file directory merging
- `github.com/alexrios/evict/doctor` — policy auditing (`journald`, `docker`, `env`, `command`)

```sh
go get github.com/alexrios/evict@latest
```

```go
package main

import (
	"fmt"

	"github.com/alexrios/evict/cache"
	"github.com/alexrios/evict/config"
	"github.com/alexrios/evict/doctor"
)

func main() {
	resolved, err := config.Load("")
	if err != nil {
		panic(err)
	}
	for _, t := range resolved.Targets {
		res, err := cache.Scan(t.Dir)
		if err == nil && res.Exists {
			fmt.Printf("%s: %s\n", t.Name, doctor.FormatBytes(res.TotalBytes))
		}
	}
}
```

## License

[AGPL-3.0](LICENSE)
