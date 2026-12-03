# Changelog

All notable changes to this project are documented in this file.

## [0.3.0] - 2026-12-03

### Added
- Cross-platform file permissions API (`POST /v1/fs/chmod`) and permissions editor modal (`ModalPermissions`) supporting POSIX numeric/symbolic modes and Windows read-only attributes, while blocking permission edits on symlinks and configured roots.
- Create-only empty file creation (`PUT /v1/fs/write` with `X-Create-Only: 1`), in-place inline file (`NewFile`) and folder (`Mkdir`) draft rows/tiles across List, Icon Grid, and Empty views, and a dedicated folder empty-area context menu.
- Per-tab per-device directory navigation, history, and selection memory (`Tab.NodeStates`, persisted via `SavedTab.NodePaths`).
- Desktop `"Minimize to Taskbar"` (`CloseActionMinimize`) close preference in Close Prompt and Settings.
- Desktop graphics rendering preference (`RenderMode`, persisted in `<StateDir>/ui.json`) defaulting to low-memory CPU software rendering (`MYGO_GPU=0`), with opt-in GPU acceleration toggle and in-app relaunch button.

### Changed
- Reduced idle desktop and tray memory usage with adaptive polling (`1s` active, `5s` idle, paused when hidden, skipping redundant redraws on unchanged snapshots) and close-to-tray window destruction with background memory reclamation.
- Gated the experimental `tsnet` backend (`tailscale.com/tsnet`, `gvisor`, `wireguard-go`) behind the opt-in `-tags tsnet` build tag so default binaries remain lighter.
- Simplified item context menus (concise `"粘贴"` label, omitting creation items reserved for folder background menus) and refined toolbar/dialog alignment.

### Fixed
- Serialized upload metadata access across `Start`, `discardPath`, and `Finish` in `internal/agent` to prevent concurrent map/metadata races.
- Guarded tray background memory reclaim timers with generations, ensured minimized windows restore cleanly on tray/second-instance activation, and ensured `Session` and embedded `Conn` close cleanly before app relaunch.

## [0.2.0] - 2026-11-24

### Added
- Unified single-binary pure-Go desktop application and background node agent (`tailfile`, `tailfile agent`, `tailfile service <install|uninstall|start|stop|status>`).
- Zero-config embedded desktop mode over in-memory transport (`memRoundTripper`) with close-to-tray background sharing.
- Native MyGo GUI with multi-tab browsing, device picker, lazy-loaded sidebar directory tree (`ui.Outline`), List and Icon grid views, desktop marquee selection, image/text/PDF previews, built-in UTF-8 text editor, and OS drag-in/drag-out.
- Configurable layout density preference (`auto`, `compact`, `standard`, `comfortable`) alongside `system`/`light`/`dark` themes, persisted in `<StateDir>/ui.json`.
- Point-to-point Tailnet transfers with chunked resumable uploads, SHA-256 verification, and non-dismissible conflict resolution.
- Scoped read/write root sandboxing, symlink escape checks, Tailscale ACL capability enforcement, and Tailnet/CORS/Host header guards.
- Per-user background service installer (`systemd --user`, `LaunchAgent`, Windows Task Scheduler) with legacy `tailfile-agent` cleanup.
- Cross-platform one-click installation scripts (`scripts/install.sh`, `scripts/install.ps1`), release packaging script (`scripts/build-all.sh`), and GitHub Actions CI & Release workflows.
