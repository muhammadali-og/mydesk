package main

// Service mode has no window or tray of its own: the SYSTEM service cannot
// show an icon on the user's desktop, and its control window is an Edge app
// window that can simply be closed. Without this process nothing on the
// taskbar says that MyDesk is still running (and can be reached) after the
// window is closed. `mydesk.exe --minimized` (the Start with Windows task, or
// the desktop helper) lands here while the service runs and keeps the icon.

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// serviceStatus reads the control window's address from the file the helper
// publishes and asks it for the ID and the number of connected devices.
func serviceStatus() (id string, sessions int, ok bool) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", 0, false
	}
	data, err := os.ReadFile(filepath.Join(base, "MyDesk", uiURLFile))
	if err != nil {
		return "", 0, false
	}
	raw := strings.TrimSpace(string(data))
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || !strings.HasPrefix(u.Host, "127.0.0.1:") {
		return "", 0, false
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+u.Host+"/ui/api/state", nil)
	req.Header.Set("X-MyDesk-UI", u.Query().Get("t"))
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return "", 0, false
	}
	defer resp.Body.Close()
	var st struct {
		ID       string
		Sessions []json.RawMessage
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&st) != nil {
		return "", 0, false
	}
	return st.ID, len(st.Sessions), true
}

// runServiceTray blocks until the user picks "Close tray icon" or the
// service goes away. watch is the single-instance "show window" listener.
func runServiceTray(ctx context.Context, watch func(context.Context, func()), logger *log.Logger) {
	var once sync.Once
	quit := make(chan struct{})
	t := startTray(trayConfig{
		Tooltip: trayTooltip("", 0),
		Open:    func() { _ = openServiceUI() }, QuitLabel: "Close tray icon",
		Quit:         func() { once.Do(func() { close(quit) }) }, // the service keeps running
		AutostartGet: autostartEnabled, AutostartSet: setAutostart,
	})
	if t == nil {
		logger.Printf("tray icon could not be created")
		return
	}
	defer t.Close()
	if watch != nil {
		go watch(ctx, func() { _ = openServiceUI() })
	}
	lastTip, gone := "", 0
	for {
		if id, n, ok := serviceStatus(); ok {
			if tip := trayTooltip(formatID(id), n); tip != lastTip {
				lastTip = tip
				t.SetInfo(tip, formatID(id))
			}
		}
		if serviceRunning() {
			gone = 0
		} else if gone++; gone >= 3 { // service switched off or uninstalled
			return
		}
		select {
		case <-quit:
			return
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}
