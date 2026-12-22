package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tapTransport records what a session sends.
type tapTransport struct {
	transport
	json   chan map[string]any
	chunks chan []byte
}

func (t tapTransport) SendJSON(_ context.Context, v any) error {
	b, _ := json.Marshal(v)
	var m map[string]any
	json.Unmarshal(b, &m)
	t.json <- m
	return nil
}

func (t tapTransport) SendChunk(_ context.Context, _ uint32, b []byte) error {
	t.chunks <- append([]byte(nil), b...)
	return nil
}

func (t tapTransport) want(tt *testing.T, typ string) map[string]any {
	tt.Helper()
	for {
		select {
		case m := <-t.json:
			if m["t"] == typ {
				return m
			}
			if m["t"] == "fs_err" {
				tt.Fatalf("waiting for %s: %v", typ, m)
			}
		case <-time.After(5 * time.Second):
			tt.Fatalf("no %s", typ)
		}
	}
}

func testSession(t *testing.T, p perms) (*session, tapTransport) {
	tr := tapTransport{json: make(chan map[string]any, 64), chunks: make(chan []byte, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ss := &session{srv: testServer(), tr: tr, ctx: ctx, stop: cancel, perm: p}
	return ss, tr
}

func testPNG(t *testing.T) ([]byte, *image.NRGBA) {
	img := image.NewNRGBA(image.Rect(0, 0, 5, 3)) // odd width: row padding
	for i := range 15 {
		img.SetNRGBA(i%5, i/5, color.NRGBA{uint8(i * 17), uint8(255 - i), uint8(i * 3), 255})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes(), img
}

func TestDIBConversion(t *testing.T) {
	b, img := testPNG(t)
	dib, err := pngToDIB(b)
	if err != nil {
		t.Fatal(err)
	}
	same := func(name string, dib []byte) {
		t.Helper()
		out, err := dibToPNG(dib)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, _ := png.Decode(bytes.NewReader(out))
		for i := range 15 {
			if r, g, b, _ := got.At(i%5, i/5).RGBA(); (color.NRGBA{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8), 255}) != img.NRGBAAt(i%5, i/5) {
				t.Fatalf("%s: pixel %d differs", name, i)
			}
		}
	}
	same("32 bit", dib)
	// 24 bit, top row first, rows padded to 4 bytes
	d24 := append([]byte(nil), dib[:dibHeader]...)
	top := int32(-3)
	binary.LittleEndian.PutUint32(d24[8:], uint32(top))
	binary.LittleEndian.PutUint16(d24[14:], 24)
	for y := range 3 {
		for x := range 5 {
			c := img.NRGBAAt(x, y)
			d24 = append(d24, c.B, c.G, c.R)
		}
		d24 = append(d24, 0)
	}
	same("24 bit", d24)
	for _, n := range []int{0, 39, 40, 41, len(dib) - 1} {
		if _, err := dibToPNG(dib[:n]); err == nil {
			t.Errorf("accepted a DIB cut to %d bytes", n)
		}
	}
	huge := append([]byte(nil), dib...)
	binary.LittleEndian.PutUint32(huge[4:], 0x7fffffff)
	if _, err := dibToPNG(huge); err == nil {
		t.Error("accepted a DIB that claims to be huge")
	}
	if _, err := pngToDIB([]byte("no picture")); err == nil {
		t.Error("accepted junk as PNG")
	}
}

// Runs in a child process with its own window station, which has its own
// clipboard: the user's is not touched.
func TestClipboardFiles(t *testing.T) {
	if os.Getenv("MYDESK_CLIP_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestClipboardFiles$", "-test.v")
		cmd.Env = append(os.Environ(), "MYDESK_CLIP_CHILD=1", "TMP="+t.TempDir())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	h, _, err := user32.NewProc("CreateWindowStationW").Call(0, 0, windows.MAXIMUM_ALLOWED, 0)
	if h == 0 {
		t.Fatalf("window station: %v", err)
	}
	if r, _, err := user32.NewProc("SetProcessWindowStation").Call(h); r == 0 {
		t.Fatalf("window station: %v", err)
	}

	ss, tr := testSession(t, perms{Clipboard: true, Files: true})
	pic, _ := testPNG(t)
	put := func(rid uint32, name string, data []byte, more bool) string {
		t.Helper()
		ss.handle(&clientMsg{T: "fs_put", Rid: rid, Dir: "@clipboard", Name: name, Size: int64(len(data)), More: more})
		tr.want(t, "fs_put_r")
		ss.handleUploadChunk(append(binary.LittleEndian.AppendUint32(nil, rid), data...))
		ss.handle(&clientMsg{T: "fs_end", Rid: rid})
		return tr.want(t, "fs_done")["path"].(string)
	}
	get := func(n int) map[string]any {
		t.Helper()
		ss.handle(&clientMsg{T: "clipget"})
		m := tr.want(t, "clip")
		if files, _ := m["files"].([]any); len(files) != n {
			t.Fatalf("clipboard holds %v, want %d items", m, n)
		}
		return m
	}

	// a picture: pasted as picture and as file
	path := put(1, "shot.png", pic, false)
	if dib := func() []byte {
		openClipboard()
		defer pCloseClipboard.Call()
		return clipboardBytes(cfDIB, 1<<20)
	}(); len(dib) != dibHeader+5*3*4 {
		t.Fatalf("no picture on the clipboard (%d bytes)", len(dib))
	}
	if got, _ := getClipboardFiles(); len(got) != 1 || got[0] != path {
		t.Fatalf("clipboard files %v, want %s", got, path)
	}

	// two files are one group, and come back byte for byte
	put(2, "a.txt", []byte("first"), true)
	second := put(3, "a.txt", []byte("second"), false)
	if filepath.Base(second) != "a (1).txt" {
		t.Errorf("second file stored as %s", second)
	}
	get(2)
	ss.handle(&clientMsg{T: "fs_get", Rid: 4, Path: "@clipboard/1"})
	if m := tr.want(t, "fs_get_r"); m["name"] != "a (1).txt" {
		t.Errorf("download named %v", m["name"])
	}
	if got := <-tr.chunks; string(got) != "second" {
		t.Errorf("downloaded %q", got)
	}
	tr.want(t, "fs_end")
	for _, p := range []string{"@clipboard/2", "@clipboard/-1", "@clipboard/x", "@clipboard/"} {
		ss.handle(&clientMsg{T: "fs_get", Rid: 5, Path: p})
		if m := <-tr.json; m["t"] != "fs_err" {
			t.Errorf("%s: %v", p, m)
		}
	}

	// a picture copied by another program (only a bitmap)
	dib, _ := pngToDIB(pic)
	openClipboard()
	pEmptyClipboard.Call()
	hg, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(len(dib)))
	p, _, _ := pGlobalLock.Call(hg)
	copy(unsafe.Slice((*byte)(uptr(p)), len(dib)), dib)
	pGlobalUnlock.Call(hg)
	pSetClipboardData.Call(cfDIB, hg)
	pCloseClipboard.Call()
	get(1)
	ss.handle(&clientMsg{T: "fs_get", Rid: 6, Path: "@clipboard/0"})
	tr.want(t, "fs_get_r")
	if img, err := png.Decode(bytes.NewReader(<-tr.chunks)); err != nil || img.Bounds().Dx() != 5 {
		t.Errorf("picture did not come back: %v", err)
	}

	// a folder is pasted as a folder, and is listed file by file
	putIn := func(rid uint32, sub, name, data string, more bool) string {
		t.Helper()
		ss.handle(&clientMsg{T: "fs_put", Rid: rid, Dir: "@clipboard", Name: name, Sub: sub, Size: int64(len(data)), More: more})
		tr.want(t, "fs_put_r")
		ss.handleUploadChunk(append(binary.LittleEndian.AppendUint32(nil, rid), data...))
		ss.handle(&clientMsg{T: "fs_end", Rid: rid})
		return tr.want(t, "fs_done")["path"].(string)
	}
	one := putIn(20, "Trip", "a.txt", "A", true)
	putIn(21, "Trip/day 1", "b.txt", "BB", true)
	putIn(22, "", "c.txt", "CCC", false)
	top := filepath.Dir(filepath.Dir(one))
	if got, _ := getClipboardFiles(); len(got) != 2 || got[0] != filepath.Join(top, "Trip") || got[1] != filepath.Join(top, "c.txt") {
		t.Fatalf("clipboard names %v", got)
	}
	files := get(3)["files"].([]any)
	if f := files[1].(map[string]any); f["sub"] != "Trip/day 1" || f["name"] != "b.txt" || f["mod"] == nil {
		t.Errorf("listed %v", f)
	}
	ss.handle(&clientMsg{T: "fs_put", Rid: 23, Dir: "@clipboard", Name: "x", Sub: "ok/..", Size: 1})
	if m := <-tr.json; m["t"] != "fs_err" {
		t.Errorf("a folder named .. : %v", m)
	}

	// the viewer hears of copies made here, not of its own, nor of a hidden password
	go ss.watchClip()
	time.Sleep(2 * clipPoll)
	quiet := func(why string) {
		t.Helper()
		select {
		case m := <-tr.json:
			t.Errorf("%s: %v", why, m)
		case <-time.After(4 * clipPoll):
		}
	}
	copied := func(format uintptr, text string) { // by another program
		u, _ := windows.UTF16FromString(text)
		openClipboard()
		pEmptyClipboard.Call()
		h, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(2*len(u)))
		p, _, _ := pGlobalLock.Call(h)
		copy(unsafe.Slice((*uint16)(uptr(p)), len(u)), u)
		pGlobalUnlock.Call(h)
		pSetClipboardData.Call(format, h)
		pCloseClipboard.Call()
	}
	ss.handle(&clientMsg{T: "clipset", Text: "from the viewer"})
	quiet("its own text")
	setClipboardText("what this PC's own MyDesk window brought from another PC")
	quiet("a copy that would go back and forth")
	copied(cfUnicodeText, "copied here")
	tr.want(t, "clipnew")
	quiet("a second announcement")
	copied(cfConcealed(), "secret")
	if m := tr.want(t, "clipnew"); m["hidden"] != true {
		t.Errorf("a hidden password: %v", m)
	}
	if m := get(0); m["hidden"] != true || m["text"] != "" {
		t.Errorf("a hidden password was sent: %v", m)
	}

	// a file that is refused takes its group with it
	first := put(30, "one.txt", []byte("1"), true)
	ss.handle(&clientMsg{T: "fs_put", Rid: 31, Dir: "@clipboard", Name: "big", Size: maxUploadBytes + 1})
	tr.want(t, "fs_err")
	if _, err := os.Stat(first); err == nil {
		t.Error("the refused group is still there")
	}
	alone := put(32, "two.txt", []byte("2"), true)
	ss.dropFiles() // the session ends in the middle of a group
	if _, err := os.Stat(alone); err == nil {
		t.Error("files of an unfinished group stay behind")
	}

	// the MyDesk window puts what was copied there on this PC's clipboard, and reads it
	api := trustUI(ss.srv)
	call := func(method, path, body string, want int) map[string]any {
		t.Helper()
		code, m := uiCall(t, api, method, "/ui/api/clip"+path, body)
		if code != want {
			t.Fatalf("%s: %d %v", path, code, m)
		}
		return m
	}
	id := func(m map[string]any) string { return fmt.Sprintf("/%v/", m["id"]) }
	old := id(call("POST", "/begin", "", 200))
	g := id(call("POST", "/begin", "", 200))
	call("POST", old+"file?name=late.txt", "", 409)
	call("POST", g+"file?name=1.txt&sub=Work/x", "", 200)
	call("POST", g+"data", strings.Repeat("z", 200<<10), 200)
	call("POST", g+"data", "end", 200)
	call("POST", g+"commit", "", 200)
	m := call("GET", "", "", 200)
	if f := m["files"].([]any); len(f) != 1 || f[0].(map[string]any)["sub"] != "Work/x" || f[0].(map[string]any)["size"] != float64(200<<10+3) {
		t.Errorf("read %v", m)
	}
	call("GET", "/file/0", "", 200)
	call("GET", "/file/1", "", 404)
	g = id(call("POST", "/begin", "", 200))
	copied(cfUnicodeText, "the user copied this meanwhile")
	if m := call("POST", g+"commit", "", 200); m["kept"] != true {
		t.Errorf("commit over a newer copy: %v", m)
	}
	tr.want(t, "clipnew")
	ss.srv.managed = true // SYSTEM must not read files for the window
	api = trustUI(ss.srv)
	call("GET", "", "", 404)

	// text wins and lists no files; without permission nothing arrives
	if err := setClipboardText("hello"); err != nil {
		t.Fatal(err)
	}
	if m := get(0); m["text"] != "hello" {
		t.Errorf("text %v", m)
	}
	ss.perm.Clipboard = false
	ss.handle(&clientMsg{T: "fs_put", Rid: 9, Dir: "@clipboard", Name: "x", Size: 1})
	if m := <-tr.json; m["t"] != "fs_err" {
		for m["t"] == "fs_end" || m["t"] == "fs_done" {
			m = <-tr.json
		}
		if m["t"] != "fs_err" {
			t.Errorf("without clipboard permission: %v", m)
		}
	}
}
