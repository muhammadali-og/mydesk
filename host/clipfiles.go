package main

// Pictures and files on the clipboard (docs/PROTOCOL_V2.md B4a "clipboard").
// They travel as ordinary fs_put / fs_get transfers under "@clipboard".

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	clipPath      = "@clipboard"
	clipMaxFiles  = 2000
	clipPoll      = 250 * time.Millisecond
	clipMaxImage  = 64 << 20 // bytes of PNG
	clipMaxPixels = 64 << 20
	clipKeep      = 24 * time.Hour // received files stay this long, so they can still be pasted after the session
)

type clipItem struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Sub  string `json:"sub,omitempty"` // the copied folder it is in: "Photos/2026"
	Mod  int64  `json:"mod,omitempty"` // Unix ms
	path string
	data []byte // a picture; it has no path
}

type clipState struct {
	mu    sync.Mutex
	grp   *clipGroup // being received
	last  uint32     // the fs_put that brought its last file so far
	items []clipItem

	own sync.Mutex // held while this session changes the clipboard
	seq uint32     // clipSeq after that, or as last announced (watchClip)
}

// clipGroup collects the files and folders of one copy in a folder of its
// own. They stay there after the session, so they can still be pasted.
type clipGroup struct {
	dir  string
	tops []string // what the clipboard will name: files and whole folders
	n    int
}

func newClipGroup() (*clipGroup, error) {
	base := filepath.Join(userTempDir(), "MyDesk clipboard")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	if old, err := os.ReadDir(base); err == nil {
		for _, e := range old {
			if i, err := e.Info(); err == nil && time.Since(i.ModTime()) > clipKeep {
				os.RemoveAll(filepath.Join(base, e.Name()))
			}
		}
	}
	dir, err := os.MkdirTemp(base, "")
	return &clipGroup{dir: dir}, err
}

func (g *clipGroup) drop() { os.RemoveAll(g.dir) }

// add records a finished file.
func (g *clipGroup) add(path string) error {
	if g.n++; g.n > clipMaxFiles {
		return errors.New("too many files for the clipboard")
	}
	rel, err := filepath.Rel(g.dir, path)
	if err != nil {
		return err
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	if top := filepath.Join(g.dir, first); !slices.Contains(g.tops, top) {
		g.tops = append(g.tops, top)
	}
	return nil
}

func (g *clipGroup) commit() error {
	var pic []byte
	if len(g.tops) == 1 && strings.EqualFold(filepath.Ext(g.tops[0]), ".png") {
		if st, err := os.Stat(g.tops[0]); err == nil && st.Mode().IsRegular() && st.Size() <= clipMaxImage {
			pic, _ = os.ReadFile(g.tops[0])
		}
	}
	return setClipboardFiles(g.tops, pic)
}

// clipFolder returns the folder for the files of the current group.
func (ss *session) clipFolder() (string, error) {
	if !ss.permissions().Clipboard {
		return "", errors.New("clipboard access is not permitted")
	}
	c := &ss.clip
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.grp == nil {
		g, err := newClipGroup()
		if err != nil {
			return "", err
		}
		c.grp = g
	}
	return c.grp.dir, nil
}

// clipDone handles a finished (ok) or failed upload to the clipboard. The
// last file of a group puts the whole group on the clipboard.
func (ss *session) clipDone(path string, more, ok bool) error {
	c := &ss.clip
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.grp
	if g == nil {
		return nil
	}
	if !ok {
		g.drop()
		c.grp = nil
		return nil
	}
	if err := g.add(path); err != nil {
		g.drop()
		c.grp = nil
		return err
	}
	if more {
		return nil
	}
	c.grp = nil
	return ss.ownClip(g.commit)
}

const clipBusy = "The clipboard is in use by another program. Copy it again."

// plainFile: a file with content. OneDrive's files are reparse points, which Go calls irregular.
func plainFile(m fs.FileMode) bool { return m&(fs.ModeType&^fs.ModeIrregular) == 0 }

// readClip reads the clipboard for whoever pastes it elsewhere: files, else
// the text, else a picture, and in "why" what can't be sent and the reason.
// files: the reader may have files; list lists them.
func readClip(files bool, list func() (items []clipItem, tooMany bool, why string)) map[string]any {
	out := map[string]any{"text": ""}
	why := ""
	if !files || !clipHasFiles() { // programs offer the names as text beside the files
		text, err := getClipboardText()
		if err != nil {
			why = clipBusy
		}
		out["text"] = text
	}
	switch {
	case why != "" || out["text"] != "":
	case !files:
		if clipHasFiles() {
			why = "File transfer is switched off for this session."
		}
	default:
		items, tooMany, reason := list()
		if len(items) > 0 {
			out["files"] = items
		}
		if tooMany {
			out["tooMany"] = true
		}
		why = reason
	}
	if why != "" {
		out["why"] = why
	}
	return out
}

// listClip lists the files and folders on the clipboard, or the picture.
// tooMany: more than a paste should carry; then nothing is listed.
// why: the first thing that had to be left out, for the user.
// shortcut: empty folders are not carried; list folders too when missed.
func listClip() (items []clipItem, tooMany bool, why string) {
	items = []clipItem{}
	paths, pic, err := getClipboardFiles()
	if err != nil {
		return items, false, clipBusy
	}
	left := func(reason string) {
		if why == "" {
			why = reason
		}
	}
	closed := func(p string) { left("\"" + filepath.Base(p) + "\" can't be opened.") }
	seen := 0
	for _, p := range paths {
		p, err := cleanAbs(p)
		if err != nil {
			left("Files on a network folder can't be copied. Copy them to a disk first.")
			continue
		}
		add := func(q, sub string, st os.FileInfo) error {
			if len(items) == clipMaxFiles {
				tooMany = true
				return fs.SkipAll
			}
			items = append(items, clipItem{Name: st.Name(), Size: st.Size(), Sub: sub, Mod: st.ModTime().UnixMilli(), path: q})
			return nil
		}
		st, err := os.Stat(p)
		if err != nil {
			closed(p)
			continue
		}
		if plainFile(st.Mode()) {
			_ = add(p, "", st)
			continue
		}
		before := len(items)
		_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error { // doesn't follow links
			if seen++; seen > 10*clipMaxFiles {
				tooMany = true
				return fs.SkipAll
			}
			if err != nil {
				closed(q)
				return nil
			}
			if !plainFile(d.Type()) {
				return nil
			}
			st, err := d.Info()
			if err == nil && !d.Type().IsRegular() { // a link to a folder (a junction) is as irregular as OneDrive's files
				if st, err = os.Stat(q); err == nil && st.IsDir() {
					return nil
				}
			}
			rel, rerr := filepath.Rel(filepath.Dir(p), filepath.Dir(q))
			if err != nil || rerr != nil {
				closed(q)
				return nil
			}
			return add(q, filepath.ToSlash(rel), st)
		})
		if len(items) == before {
			left("The folder \"" + filepath.Base(p) + "\" is empty.")
		}
	}
	if tooMany {
		return []clipItem{}, true, ""
	}
	if len(items) == 0 && len(pic) > 0 && len(pic) <= clipMaxImage {
		items = append(items, clipItem{Name: "clipboard.png", Size: int64(len(pic)), data: pic})
	}
	if len(paths) == 0 && len(items) == 0 && clipVirtualFiles() {
		left("Files inside a ZIP, an e-mail or a phone can't be copied directly. Save them in a folder first.")
	}
	return items, false, why
}

// clipItems is listClip for this session's viewer; the downloads that follow
// refer to it.
func (ss *session) clipItems() ([]clipItem, bool, string) {
	items, tooMany, why := listClip()
	if len(items) > 0 || why == "" { // else what is being fetched stays valid
		ss.clip.mu.Lock()
		ss.clip.items = items
		ss.clip.mu.Unlock()
	}
	if len(items) > 0 || why != "" {
		ss.srv.logf("clipboard: %d files for %s. %s", len(items), ss.info.Name, why)
	}
	return items, tooMany, why
}

// answerClip answers a clipget.
func (ss *session) answerClip() {
	c := &ss.clip
	c.own.Lock() // watchClip must not take what reading changes for a new copy
	before := clipSeq()
	out := readClip(ss.permissions().Files, func() (items []clipItem, tooMany bool, why string) {
		if ss.fsDo(func() { items, tooMany, why = ss.clipItems() }) != nil && clipHasFiles() { // the files are read as the signed-in user
			why = "The files can't be read right now."
		}
		return
	})
	if before == c.seq { // else watchClip has yet to announce it
		c.seq = max(before, clipReadSeq.Load()) // nothing may have been read
	}
	c.own.Unlock()
	out["t"] = "clip"
	ss.sendJSON(out)
}

// ownClip runs fn, which changes the clipboard for this session's viewer:
// watchClip must not announce that change back to it.
func (ss *session) ownClip(fn func() error) error {
	ss.clip.own.Lock()
	defer ss.clip.own.Unlock()
	err := fn()
	if err == nil {
		ss.clip.seq = clipSeq()
	}
	return err
}

// watchClip tells the viewer when something new was copied on this PC, by
// whatever means. The viewer then asks for it (clipget).
func (ss *session) watchClip() {
	c := &ss.clip
	c.own.Lock()
	last := clipSeq()
	c.seq = last
	c.own.Unlock()
	t := time.NewTicker(clipPoll)
	defer t.Stop()
	for {
		select {
		case <-ss.ctx.Done():
			return
		case <-t.C:
		}
		c.own.Lock()
		now := clipSeq()
		settled := now == last // programs fill the clipboard in several steps
		last = now
		fresh := settled && now != c.seq
		if fresh {
			c.seq = now
		}
		c.own.Unlock()
		if !fresh || !ss.permissions().Clipboard || clipRemote() {
			continue
		}
		if clipConcealed() {
			ss.sendJSON(map[string]any{"t": "clipnew", "hidden": true}) // so that the viewer doesn't replace it
		} else {
			ss.sendJSON(map[string]string{"t": "clipnew"})
		}
	}
}

// openDownload opens what an fs_get names: a file, or "@clipboard/<n>" from
// the last clipget.
func (ss *session) openDownload(path string) (r io.ReadCloser, name string, size int64, err error) {
	if n, ok := strings.CutPrefix(path, clipPath+"/"); ok {
		i, err := strconv.Atoi(n)
		ss.clip.mu.Lock()
		items := ss.clip.items
		ss.clip.mu.Unlock()
		if err != nil || i < 0 || i >= len(items) || !ss.permissions().Clipboard {
			return nil, "", 0, errors.New("no longer on the clipboard")
		}
		if it := items[i]; it.data != nil {
			return io.NopCloser(bytes.NewReader(it.data)), it.Name, it.Size, nil
		}
		path = items[i].path
	}
	p, err := cleanAbs(path)
	if err != nil {
		return nil, "", 0, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, "", 0, errors.New("cannot open file")
	}
	st, err := f.Stat()
	if err != nil || !plainFile(st.Mode()) {
		f.Close()
		return nil, "", 0, errors.New("not a regular file")
	}
	ss.srv.logf("download %s by %s", p, ss.info.Name)
	return f, st.Name(), st.Size(), nil
}

const dibHeader = 40

// pngToDIB converts a PNG to a packed 32-bit CF_DIB, on white where it is
// transparent.
func pngToDIB(b []byte) ([]byte, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > clipMaxPixels/cfg.Height {
		return nil, errors.New("not a usable PNG picture")
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	w, h := cfg.Width, cfg.Height
	out := make([]byte, dibHeader+w*h*4)
	le := binary.LittleEndian
	le.PutUint32(out, dibHeader)
	le.PutUint32(out[4:], uint32(w))
	le.PutUint32(out[8:], uint32(h)) // positive: bottom row first
	le.PutUint16(out[12:], 1)
	le.PutUint16(out[14:], 32)
	le.PutUint32(out[20:], uint32(w*h*4))
	min := img.Bounds().Min
	for y := range h {
		row := out[dibHeader+(h-1-y)*w*4:]
		for x := range w {
			r, g, b, a := img.At(min.X+x, min.Y+y).RGBA() // premultiplied, 16 bit
			white := 0xffff - a
			row[x*4], row[x*4+1], row[x*4+2], row[x*4+3] = byte((b+white)>>8), byte((g+white)>>8), byte((r+white)>>8), 255
		}
	}
	return out, nil
}

// dibToPNG converts a packed CF_DIB (24 or 32 bits, what Windows makes of any
// copied picture) to PNG.
func dibToPNG(b []byte) ([]byte, error) {
	bad := errors.New("unsupported picture format")
	if len(b) < dibHeader {
		return nil, bad
	}
	le := binary.LittleEndian
	hdr, w, h := int(le.Uint32(b)), int(int32(le.Uint32(b[4:]))), int(int32(le.Uint32(b[8:])))
	bits, comp := int(le.Uint16(b[14:])), le.Uint32(b[16:])
	up := h > 0
	if !up {
		h = -h
	}
	if hdr < dibHeader || hdr > 1<<10 || w <= 0 || h <= 0 || w > clipMaxPixels/h || (bits != 24 && bits != 32) || (comp != 0 && comp != 3) {
		return nil, bad
	}
	off := hdr + int(le.Uint32(b[32:]))*4 // optional palette
	if comp == 3 {
		m := dibHeader // the masks follow a 40-byte header, or are its next fields
		if len(b) < m+12 || le.Uint32(b[m:]) != 0xff0000 || le.Uint32(b[m+4:]) != 0xff00 || le.Uint32(b[m+8:]) != 0xff {
			return nil, bad
		}
		if hdr == dibHeader {
			off += 12
		}
	}
	stride := (w*bits/8 + 3) &^ 3
	if off < 0 || off > len(b) || len(b)-off < stride*h {
		return nil, bad
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		sy := y
		if up {
			sy = h - 1 - y
		}
		row := b[off+sy*stride:]
		for x := range w {
			p := row[x*bits/8:]
			img.SetNRGBA(x, y, color.NRGBA{R: p[2], G: p[1], B: p[0], A: 255})
		}
	}
	var out bytes.Buffer
	err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&out, img)
	return out.Bytes(), err
}
