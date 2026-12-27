# Blood Rewrite Parity Tracker (`mel/bloodwrite`)

Tracks the staged port of `tork` from Go (`anacrolix/torrent`) to **Blood (`0.0.19`)** + **`nexxeln/btorrent`**, following the same incremental workspace layout as `nexxeln/torrential`.

Go remains intact and runnable as the reference oracle while Blood packages achieve full feature parity and pass the pre-release verification gate.

## Architecture Map

| Blood Package | Replaces Go Packages | Status |
|---|---|---|
| `pkg/core` | `internal/intake`, semver/tags, path safety, byte/rate units, ranking weights, pure-Blood ISO 18004 QR encoder (`qr.blood`) | **Done** (`caps: []`, 6 tests) |
| `pkg/config` | `internal/config`, `internal/state`, `internal/proxy`, category organization, Continue Watching (`watch_history.json`), seed caps, `on_complete` hooks, `quiet_hours`, RSS rules | **Done** (6 tests) |
| `pkg/search` | `internal/rank`, `internal/autopilot`, `provider.MergeAll` | **Done** (`caps: []`, 5 tests) |
| `pkg/fetch` | `internal/provider/{knaben,nyaa,yts,piratebay,eztv,rss}`, `internal/aggregator` | **Done** (single-wave parallel mirror hedging + SWR disk search cache + HTTPS RSS fetcher, 7 tests) |
| `pkg/engine` | `internal/engine` (powered by `third_party/btorrent`) | **Done** (`btorrent.Session`, native `.fastresume` save/load, `Engine.files` + `set_file_priority`, adaptive 10ms/250ms polling, live rate limits, strict proxy + VPN binding, `peers()` inspector, 32-bucket piece heatmap, dynamic scrub deadlines, loopback swarm + fastresume tests, 5 tests) |
| `pkg/stream` | `internal/stream` | **Done** (video/subtitle selection, SRT→WebVTT, zero-copy `sendfile` HTTP `206 Partial Content` Range server, live `ffmpeg` chunked fMP4 MKV remux streamer, pure-Blood UPnP/DLNA SSDP discovery & AVTransport TV cast, IINA/mpv/VLC launcher, 5 tests) |
| `pkg/daemon` | `internal/session`, `internal/automation`, `internal/updater` | **Done** (UNIX-socket JSON RPC IPC `blood.sock` with file-picker ops, zero-friction `ensure_daemon_running`, seed ratio/time policy, `quiet_hours` scheduler, `on_complete` hooks, watch-folder `.added`, RSS rule matcher, native HTTPS self-updater + NIST SHA-256 + atomic swap & rollback, 9 tests) |
| `pkg/web` | `internal/webui` | **Done** (16-worker concurrent `Channel<Fd>` HTTP/1.1 server with full multi-packet `Content-Length` framing, fully embedded natural minimal light/dark `ui.html`, Continue Watching `/api/watch`, live 32-segment piece bar + peer drawer + selective file picker `/api/files`, one-click Stream `/api/play`, zero-copy `/api/media/video`, live MKV `/api/media/remux`, `/api/media/sub`, `--lan` constant-time token + QR code, qBittorrent v2 API shim `/api/v2/*`, 5 tests) |
| `pkg/tui` | `internal/tui` | **Done** (raw-mode ANSI TUI: live `blood.sock` daemon bridge, monochrome `▁▂▃▄▅▆▇█` speed sparkline, UTF-8 piece bars, SWR cached search, Results sort/filter/zero-seed, Downloads live pause/resume/remove, Sources health, 3 tests) |
| `pkg/cli` | `cmd/tork` | **Done** (`bin/tork-blood` native release binary: TUI, `search [--fresh]`, `autopilot`, `download`, `add` auto-daemon, `play` live stream-while-downloading via `btorrent.Session.want_range`, `daemon` with fastresume + watch/RSS/quiet-hours/idle-update + seed caps & hooks, `status`, `peers`, `files`, `cast`, `install-handler`, `stop`, `limits`, `share` with LAN magnet + QR, `web [--lan]` with QR & qBittorrent v2 API, `watch`, `doctor`, `update [--check|--version|--rollback]`) |

## CI & Release Workflows
- `.github/workflows/blood-ci.yml`: runs `blood check`, `blood lint`, `blood test --engine native`, and `blood build --release` on `macos-15` (arm64) + `ubuntu-latest` (x86_64), plus Go oracle `go vet && go test -race`.
- `.github/workflows/release.yml`: builds native Blood binaries for `darwin-arm64`, `linux-amd64`, `linux-arm64` (+ Go fallback for `darwin-amd64`, `windows-amd64`) with per-asset `.sha256` and combined `SHA256SUMS.txt`.

## Verification Gate (Triple-Checked)
1. `blood check pkg/core pkg/config pkg/search pkg/fetch pkg/engine pkg/stream pkg/daemon pkg/web pkg/tui pkg/cli`
2. `blood lint pkg/core pkg/config pkg/search pkg/fetch pkg/engine pkg/stream pkg/daemon pkg/web pkg/tui pkg/cli` (`0 lint findings`)
3. `blood test --engine native` across all 9 testable packages (`51/51` native LLVM tests) + `blood build cli.main -o bin/tork-blood --release`
4. `go vet ./... && go test -count=1 -race -timeout 5m ./...` (`22/22` Go packages)
5. Live E2E suite: auto-spawn daemon, fastresume flush & reload, watch-dir live ingestion, `files` picker, live `ffmpeg` `/api/media/remux` MKV→fMP4 streaming, 10-way concurrent HTTP fan-out, qBittorrent v2 API, Continue Watching, `install-handler` dry verification, and Apple `CoreImage` QR scan decode.
