package main

// The device's identity key is kept encrypted at rest with DPAPI (roadmap #7).
// The desktop app's key is bound to the signed-in Windows account. The
// service's key is bound to this PC (machine scope): its folder is readable
// only by SYSTEM and Administrators, and an elevated `mydesk -service install`
// or `-machine` command must be able to read and write it too. Either way a
// copied config.json is useless on another PC.

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var dpapiEntropy = []byte("MyDesk identity key v1")

func dpapiBlob(b []byte) *windows.DataBlob {
	if len(b) == 0 {
		return &windows.DataBlob{}
	}
	return &windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
}

func dpapiOut(out *windows.DataBlob) []byte {
	b := unsafe.Slice(out.Data, out.Size)
	cp := append([]byte(nil), b...)
	clear(b) // the decrypted key must not linger in freed memory
	windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return cp
}

func protectSecret(plain []byte, machine bool) ([]byte, error) {
	flags := uint32(windows.CRYPTPROTECT_UI_FORBIDDEN)
	if machine {
		flags |= windows.CRYPTPROTECT_LOCAL_MACHINE
	}
	var out windows.DataBlob
	if err := windows.CryptProtectData(dpapiBlob(plain), nil, dpapiBlob(dpapiEntropy), 0, nil, flags, &out); err != nil {
		return nil, err
	}
	return dpapiOut(&out), nil
}

// isMachineConfig: the config lives in the service's folder. A
// MYDESK_CONFIG_DIR folder (portable, tests) is anyone's, so it keeps user
// scope: machine scope would let any local program decrypt it.
func isMachineConfig(path string) bool {
	if os.Getenv("MYDESK_CONFIG_DIR") != "" {
		return false
	}
	d, err := machineConfigDir()
	return err == nil && strings.EqualFold(filepath.Clean(filepath.Dir(path)), filepath.Clean(d))
}

func unprotectSecret(blob []byte) ([]byte, error) {
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(dpapiBlob(blob), nil, dpapiBlob(dpapiEntropy), 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	return dpapiOut(&out), nil
}
