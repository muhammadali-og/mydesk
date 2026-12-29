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
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestPlainFile(t *testing.T) {
	for m, want := range map[fs.FileMode]bool{
		0: true, 0o666: true, fs.ModeIrregular | 0o666: true, // OneDrive's
		fs.ModeDir: false, fs.ModeDir | fs.ModeIrregular: false, fs.ModeSymlink: false, fs.ModeNamedPipe: false, fs.ModeDevice: false,
	} {
		if plainFile(m) != want {
			t.Errorf("%v: want %v", m, want)
		}
	}
}

// copyLate copies a file as Explorer does: the clipboard gets its content when somebody reads it.
func copyLate(t *testing.T, path string) {
	t.Helper()
	desk, _, err := pCreateDesktopW.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("late"))), 0, 0, 0, desktopGenericAll, 0)
	if desk == 0 {
		t.Fatalf("desktop: %v", err)
	}
	drop := append(make([]uint16, 10), windows.StringToUTF16(path)...) // DROPFILES
	drop[0], drop[8] = 20, 1
	drop = append(drop, 0)
	render := windows.NewCallback(func(h, msg, wp, lp uintptr) uintptr {
		if msg == 0x305 { // WM_RENDERFORMAT
			g, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(2*len(drop)))
			p, _, _ := pGlobalLock.Call(g)
			copy(unsafe.Slice((*uint16)(uptr(p)), len(drop)), drop)
			pGlobalUnlock.Call(g)
			pSetClipboardData.Call(wp, g)
			return 0
		}
		r, _, _ := user32.NewProc("DefWindowProcW").Call(h, msg, wp, lp)
		return r
	})
	ready := make(chan error)
	go func() {
		runtime.LockOSThread() // for good: the thread stays on its desktop
		if r, _, err := user32.NewProc("SetThreadDesktop").Call(desk); r == 0 {
			ready <- err
			return
		}
		h, _, err := user32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("STATIC"))), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
		if h == 0 {
			ready <- err
			return
		}
		user32.NewProc("SetWindowLongPtrW").Call(h, ^uintptr(3), render) // GWLP_WNDPROC
		pOpenClipboard.Call(h)
		pEmptyClipboard.Call()
		pSetClipboardData.Call(cfHDrop, 0)
		pCloseClipboard.Call()
		ready <- nil
		var msg [64]byte
		for {
			user32.NewProc("GetMessageW").Call(uintptr(unsafe.Pointer(&msg[0])), 0, 0, 0)
			user32.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&msg[0])))
		}
	}()
	if err := <-ready; err != nil {
		t.Fatalf("late copy: %v", err)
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
	if got, _, _ := getClipboardFiles(); len(got) != 1 || got[0] != path {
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
	if got, _, _ := getClipboardFiles(); len(got) != 2 || got[0] != filepath.Join(top, "Trip") || got[1] != filepath.Join(top, "c.txt") {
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

	// a program that fills in the files only when they are read: still one copy, and the text beside files doesn't count
	late := filepath.Join(t.TempDir(), "late.txt")
	os.WriteFile(late, []byte("late"), 0o600)
	copyLate(t, late)
	tr.want(t, "clipnew")
	get(1)
	quiet("the same copy, read")
	openClipboard()
	hg, _, _ = pGlobalAlloc.Call(gmemMoveable, 4)
	p, _, _ = pGlobalLock.Call(hg)
	*(*[2]uint16)(uptr(p)) = [2]uint16{'x', 0}
	pGlobalUnlock.Call(hg)
	pSetClipboardData.Call(cfUnicodeText, hg)
	pCloseClipboard.Call()
	tr.want(t, "clipnew")
	if m := get(1); m["text"] != "" || m["why"] != nil {
		t.Errorf("files and text: %v", m)
	}
	ss.perm.Files = false
	if m := get(0); m["text"] != "x" {
		t.Errorf("files and text, without the right to files: %v", m)
	}
	setClipboardFiles([]string{late}, nil)
	if m := get(0); !strings.Contains(fmt.Sprint(m["why"]), "switched off") {
		t.Errorf("files without the right to them: %v", m)
	}
	ss.perm.Files = true

	// what can't be sent says why, beside what can
	empty := filepath.Join(t.TempDir(), "Nothing")
	os.Mkdir(empty, 0o700)
	for path, why := range map[string]string{`\\server\share\a.txt`: "network folder", empty: `"Nothing" is empty`, empty + "2": `"Nothing2" can't be opened`} {
		setClipboardFiles([]string{path}, nil)
		if m := get(0); !strings.Contains(fmt.Sprint(m["why"]), why) {
			t.Errorf("%s: %v", path, m)
		}
		setClipboardFiles([]string{path, late}, nil)
		if m := get(1); !strings.Contains(fmt.Sprint(m["why"]), why) {
			t.Errorf("%s and a good file: %v", path, m)
		}
	}
	linked := filepath.Join(t.TempDir(), "Linked") // a junction in a folder is left out, as "My Music" in Documents
	os.Mkdir(linked, 0o700)
	os.WriteFile(filepath.Join(linked, "a.txt"), []byte("a"), 0o600)
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(linked, "My Music"), empty).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	setClipboardFiles([]string{linked}, nil)
	get(1)
	ss.srv.userFS = func() (fsWorker, error) { return nil, errFSClosed } // nobody to read them as: said once, not again and again
	copied(cfHDrop, "")
	tr.want(t, "clipnew")
	if m := get(0); m["why"] == nil {
		t.Errorf("files that can't be read: %v", m)
	}
	quiet("the same copy, not read")
	ss.srv.userFS = nil
	copied(cfVirtualFiles(), "from a ZIP")
	tr.want(t, "clipnew")
	if m := get(0); !strings.Contains(fmt.Sprint(m["why"]), "ZIP") {
		t.Errorf("files inside a ZIP: %v", m)
	}

	// a file that is refused takes its group with it
	first := put(30, "one.txt", []byte("1"), true)
	ss.handle(&clientMsg{T: "fs_put", Rid: 31, Dir: "@clipboard", Name: "big", Size: maxUploadBytes + 1})
	tr.want(t, "fs_err")
	if _, err := os.Stat(first); err == nil {
		t.Error("the refused group is still there")
	}
	first = put(33, "one.txt", []byte("1"), true) // cancelled when its last byte had arrived, before the next file began
	ss.handle(&clientMsg{T: "fs_cancel", Rid: 99})
	if _, err := os.Stat(first); err != nil {
		t.Error("the end of another transfer drops the group")
	}
	ss.handle(&clientMsg{T: "fs_cancel", Rid: 33})
	if _, err := os.Stat(first); err == nil {
		t.Error("the files of a cancelled copy stay for the next one")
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
	part := func(n int, seq any, want int) string {
		t.Helper()
		req := httptest.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:1/ui/api/clip/file/%d?seq=%.0f&at=%d&len=10", n, seq, 200<<10-2), nil)
		req.Header.Set("X-MyDesk-UI", "tok")
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("file %d: %d %s", n, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	if s := part(0, m["seq"], 200); s != "zzend" {
		t.Errorf("part of a file: %q", s)
	}
	part(1, m["seq"], 404)
	part(0, m["seq"].(float64)+1, 404) // numbers of another list
	g = id(call("POST", "/begin", "", 200))
	call("POST", g+"file?name=stop.txt", "", 200)
	groups := func() int {
		n, _ := os.ReadDir(filepath.Join(userTempDir(), "MyDesk clipboard"))
		return len(n)
	}
	n := groups()
	call("POST", g+"cancel", "", 200)
	if groups() != n-1 {
		t.Error("a cancelled copy stays on the disk")
	}
	call("POST", g+"data", "x", 409)
	g = id(call("POST", "/begin", "", 200))
	copied(cfUnicodeText, "the user copied this meanwhile")
	if m := call("POST", g+"commit", "", 200); m["kept"] != true {
		t.Errorf("commit over a newer copy: %v", m)
	}
	tr.want(t, "clipnew")
	g = id(call("POST", fmt.Sprintf("/begin?since=%d", clipSeq()-1), "", 200)) // it was interrupted, and began before that copy
	if m := call("POST", g+"commit", "", 200); m["kept"] != true {
		t.Errorf("a copy that started over, over a newer one: %v", m)
	}
	g = id(call("POST", "/begin", "", 200))
	call("POST", g+"file?name=asked.txt", "", 200)
	copied(cfUnicodeText, "a word copied meanwhile")
	tr.want(t, "clipnew")
	if m := call("POST", g+"commit?force=1", "", 200); m["seq"] == nil {
		t.Errorf("commit of what the user asked for: %v", m)
	}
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
