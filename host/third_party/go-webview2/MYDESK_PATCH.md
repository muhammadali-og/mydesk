# go-webview2 v1.0.22, patched for MyDesk

Copied unchanged from `github.com/wailsapp/go-webview2@v1.0.22` (MIT, see LICENSE)
and wired in with a `replace` in `host/go.mod`. Only `pkg/edge/chromium.go` is changed:

1. `Focus()` no longer calls `errorCallback` (which does `os.Exit(1)`) when
   `MoveFocus` fails; it logs and ignores the error. Wails calls `Focus()` on every
   WM_SETFOCUS, and the failure silently killed the whole app (seen 2026-12-06).
2. `globalErrorHandler` prints the error with `log` instead of `fmt`, so it reaches
   `mydesk.log` (the GUI app discards stdout).

Still unfixed upstream in v1.0.23. When upgrading Wails, re-apply or drop if fixed.
