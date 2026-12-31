# go-webview2 v1.0.22, patched for MyDesk

Copied unchanged from `github.com/wailsapp/go-webview2@v1.0.22` (MIT, see LICENSE)
and wired in with a `replace` in `host/go.mod`. Changed are `pkg/edge/chromium.go` and the new `pkg/edge/restart.go`:

1. `Focus()` no longer calls `errorCallback` (which does `os.Exit(1)`) when
   `MoveFocus` fails; it logs and ignores the error. Wails calls `Focus()` on every
   WM_SETFOCUS, and the failure silently killed the whole app (seen 2026-12-06).
2. `globalErrorHandler` prints the error with `log` instead of `fmt`, so it reaches
   `mydesk.log` (the GUI app discards stdout).
3. When the browser engine ends, `restart.go` starts it again and loads the page
   instead of ending the app ("The WebView2 process crashed"); an engine that can't
   start yet (the last one is still ending) is tried for 9 s. After the first start
   `errorCallback` only logs.
4. The engine starts with `--disable_direct_composition_video_overlays=1`: no video
   planes of their own, which flicker on some graphics chips when something lies over them.
5. An engine that can't start ends the app with exit code 3, not 1: 1 is what "End task"
   leaves, which stops MyDesk's service (`exitFailed` in `host/main.go`).

Still unfixed upstream in v1.0.23. When upgrading Wails, re-apply or drop if fixed.
