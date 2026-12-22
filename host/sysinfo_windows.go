//go:build windows

package main

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var pGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")

func gib(n uint64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

// sysInfo is what the viewer's "System" panel shows, as label and value.
func sysInfo() [][2]string {
	out := [][2]string{}
	add := func(k, v string) {
		if v != "" {
			out = append(out, [2]string{k, v})
		}
	}
	reg := func(path, name string) string {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
		if err != nil {
			return ""
		}
		defer k.Close()
		s, _, _ := k.GetStringValue(name)
		return s
	}
	host, _ := os.Hostname()
	add("Computer", host)
	const nt = `SOFTWARE\Microsoft\Windows NT\CurrentVersion`
	v := windows.RtlGetVersion()
	name := "10"
	if v.BuildNumber >= 22000 {
		name = "11" // the registry's ProductName still says 10
	}
	add("Windows", fmt.Sprintf("%s %s %s (build %d)", name, reg(nt, "EditionID"), reg(nt, "DisplayVersion"), v.BuildNumber))
	add("Processor", reg(`HARDWARE\DESCRIPTION\System\CentralProcessor\0`, "ProcessorNameString"))
	mem := struct {
		size, load                                     uint32
		total, avail, pTotal, pAvail, vTotal, vAv, ext uint64
	}{}
	mem.size = uint32(unsafe.Sizeof(mem))
	if r, _, _ := pGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&mem))); r != 0 {
		add("Memory", gib(mem.avail)+" of "+gib(mem.total)+" free")
	}
	for _, d := range listDrives() {
		p := windows.StringToUTF16Ptr(d)
		if windows.GetDriveType(p) != windows.DRIVE_FIXED {
			continue
		}
		var free, total uint64
		if windows.GetDiskFreeSpaceEx(p, nil, &total, &free) == nil {
			add("Drive "+d[:2], gib(free)+" of "+gib(total)+" free")
		}
	}
	up := windows.DurationSinceBoot()
	add("Running for", strings.TrimPrefix(fmt.Sprintf("%d days %d h %d min", int(up/(24*time.Hour)), int(up/time.Hour)%24, int(up/time.Minute)%60), "0 days "))
	lanInterfaces(func(i net.Interface, n *net.IPNet) { add(i.Name, n.IP.String()) })
	add("MyDesk", version)
	return out
}
