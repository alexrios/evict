# Examples

Copy any snippet into your config directory (`~/.config/evict/` on Linux, `~/Library/Application Support/evict/` on macOS)—`evict` automatically loads `config.toml` first and then merges every other `*.toml` file in alphabetical order—or test one directly with `--config`:

```sh
evict doctor --config examples/sccache.toml
```

| File | Description |
| :--- | :--- |
| [sccache.toml](sccache.toml) | Track `~/.cache/sccache` and check `SCCACHE_CACHE_SIZE` |
| [docker.toml](docker.toml) | Verify Docker BuildKit GC policy and daemon reachability |
| [linux-extras.toml](linux-extras.toml) | Example Linux targets and checks (`whisper`, `flatpak`) |
| [macos-extras.toml](macos-extras.toml) | Example macOS target (`Homebrew`) |
