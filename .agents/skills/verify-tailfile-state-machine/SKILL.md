---
name: verify-tailfile-state-machine
description: Run explicit-state BFS formal model checking, bounded path-sandbox checks, and headless MyGo UI invariant verification for unified tailfile (internal/gui/session.go, tree.go, pathbox.go, names.go, persist.go, view.go, mobile.go). Use when modifying tab lifecycle, sidebar directory tree, folder navigation, read/write root sandboxing, selection/write gating, conflict/settings modals, or mobile Drawer/Sheet state transitions.
---

# Verify Tailfile UI State Machine & Formal Checks

Run this verification workflow whenever changing navigation, tabs, read/write sandboxing, selection resets, settings drafts, conflict handling, or responsive desktop/mobile layout in `internal/gui`.

## Commands

```powershell
# 1. Explicit-state BFS, bounded path-sandbox, permission, & host lifecycle checks (fast, pure Go)
go test -count=1 -v ./internal/gui -run "TestFormal|TestPath|TestPerm|TestDecide|TestFileURI|TestRemoteAncestor|TestSidebarChildren|TestSyncSidebar|TestPersist|TestNewTabBlank|TestApplyRenderMode|TestPoll|TestDesktopWindowHost"

# 2. Full headless MyGo UI verification (INV-1..INV-8 + interaction tests against embedded Demo cluster)
go test -count=1 -v ./internal/gui -run TestVerify

# 3. Full suite (agent, cliflag, guitoken, gui, CLI)
go test -count=1 ./...
```

## Covered Invariants

1. `TestFormalTabAndNavigationInvariants`: Exhaustive BFS across `NewTab` (blank Scheme 1 tab), `OpenNodeInNewTab`, `CloseTab`, `CloseTabByID`, `SwitchTab`, `ReopenClosedTab`, `SelectNode`, `SelectNodePath`, `Navigate`, `GoBack`, `GoForward`, `GoUp` verifying `len(Tabs) >= 1`, `0 <= ActiveIdx < len(Tabs)`, blank-tab isolation, `History[HistIdx] == Path`, `NodeStates` history/selection bounds, and `PathIsUnderAny(Path, ReadRoots)`.
2. `TestFormalFolderChangeClearsTransientState`: Exhaustive transition × editor matrix proving filter text, inline editors (`Mkdir`, `NewFile`, `Rename`, `Goto`), `ModalDelete`, `ModalPermissions`, and foreign selections clear across every folder/tab transition.
3. `TestFormalModalAndWriteGating`: Proves read-only nodes disable all write operations (`Mkdir`, `NewFile`, `Rename`, `Delete`, `ModalPermissions`, `Paste`) and active `ConflictPrompt` preempts overlays and resists Esc/outside dismissal.
4. `TestFormalPathSandboxBoundedInputs`: Verifies lexical resolution (`CanonicalizeRemote`, `PathIsUnder`, `ParentRemote`, `RemoteAncestorPaths`) blocks `..`, backslash, UNC, and sibling-prefix escapes (`/srv/alpha2` vs `/srv/alpha`).
5. `TestFormalSettingsDraftIsolation`: Verifies `SettingsDraft` edits do not mutate live session state on `CancelSettings` and commit cleanly on `SaveSettings`.
6. `TestVerifyINV1..INV8`, `TestVerifyEmptyAreaContextMenuListGridAndEmpty`, `TestVerifyInPlaceMkdirListGridAndEmpty`, `TestVerifyInPlaceNewFileListGridAndEmpty`, `TestVerifyPermissionsModalPOSIXAndWindows`, `TestVerifyPerNodeNavigationStateRestore`: Drives rendered desktop (`1220x780`) and mobile (`390x844`) views with `ui.NewTester` against `agent.StartEmbedded(..., Demo: true)`, covering live previews, built-in UTF-8 plain-text editor (`ModalDocEdit`, conflict detection, dirty close guard, read-only viewer), cross-platform permission editor (`ModalPermissions`), in-place `NewFile`, `Mkdir`, and `Rename`, folder empty-area & entry context menus, per-tab device navigation recall, native `ui.Outline` lazy directory tree, middle-click tab close, aligned `+` button, blank New Tab device picker, file transfers, non-dismissible conflicts, mobile drawer/sheets, dark/light themes, persisted `RenderMode` (`software` by default vs `gpu`), adaptive polling (`1s` active / `5s` idle with unchanged-snapshot wake skip and suspension when `WindowHidden()`), and `desktopWindowHost` close-to-tray destroy/recreate lifecycle.
7. `TestFormalDocEditorInvariants` & `TestFormalPerNodeStatePreservation`: Verifies read-only gating on `ModalDocEdit`, dirty close guard interception in `SyncOverlays`, preservation of unsaved buffer edits across `ConflictPrompt` preemption, and per-tab device `NodeStates` snapshot/restore/shrink clamping/persistence (`SavedTab.NodePaths`).
8. `TestDecideWindowClose`, `TestPersistClampsWidthsAndCloseAction`, & `TestApplyRenderModeEnv`: Verifies `CloseActionAsk`, `CloseActionMinimize` (`CloseMinimizeWindow`), `CloseActionTray` (with trayless fallback to minimize), `CloseActionQuit`, and `RenderMode` default `software` (`MYGO_GPU=0` unless externally overridden) + relaunch env handling.
