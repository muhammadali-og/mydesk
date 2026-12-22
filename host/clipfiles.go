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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	clipPath      = "@clipboard"
	clipMaxFiles  = 100
	clipMaxImage  = 64 << 20 // bytes of PNG
	clipMaxPixels = 64 << 20
	clipKeep      = 24 * time.Hour // received files stay this long, so they can still be pasted after the session
)

type clipItem struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	path string
	data []byte // a picture; it has no path
}

type clipState struct {
	mu    sync.Mutex
	dir   string   // folder of the group being received; "" = none
	paths []string // its finished files
	items []clipItem
}

// clipFolder returns the folder for the files of the current group.
func (ss *session) clipFolder() (string, error) {
	if !ss.permissions().Clipboard {
		return "", errors.New("clipboard access is not permitted")
	}
	c := &ss.clip
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dir != "" {
		return c.dir, nil
	}
	base := filepath.Join(userTempDir(), "MyDesk clipboard")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	if old, err := os.ReadDir(base); err == nil {
		for _, e := range old {
			if i, err := e.Info(); err == nil && time.Since(i.ModTime()) > clipKeep {
				os.RemoveAll(filepath.Join(base, e.Name()))
			}
		}
	}
	dir, err := os.MkdirTemp(base, "")
	if err != nil {
		return "", err
	}
	c.dir, c.paths = dir, nil
	return dir, nil
}

// clipDone handles a finished (ok) or failed upload to the clipboard. The
// last file of a group puts the whole group on the clipboard.
func (ss *session) clipDone(path string, more, ok bool) error {
	c := &ss.clip
	c.mu.Lock()
	defer c.mu.Unlock()
	if !ok || len(c.paths) >= clipMaxFiles {
		if c.dir != "" {
			os.RemoveAll(c.dir)
		}
		c.dir, c.paths = "", nil
		if ok {
			return errors.New("too many files for the clipboard")
		}
		return nil
	}
	c.paths = append(c.paths, path)
	if more {
		return nil
	}
	paths := c.paths
	c.dir, c.paths = "", nil
	var pic []byte
	if len(paths) == 1 && strings.EqualFold(filepath.Ext(paths[0]), ".png") {
		if st, err := os.Stat(paths[0]); err == nil && st.Size() <= clipMaxImage {
			pic, _ = os.ReadFile(paths[0])
		}
	}
	return setClipboardFiles(paths, pic)
}

// clipItems lists what the clipboard holds besides text and remembers it for
// the downloads that follow.
func (ss *session) clipItems() []clipItem {
	paths, pic := getClipboardFiles()
	items := []clipItem{}
	for _, p := range paths {
		p, err := cleanAbs(p)
		if err != nil {
			continue
		}
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && len(items) < clipMaxFiles {
			items = append(items, clipItem{Name: st.Name(), Size: st.Size(), path: p})
		}
	}
	if len(items) == 0 && len(pic) > 0 && len(pic) <= clipMaxImage {
		items = append(items, clipItem{Name: "clipboard.png", Size: int64(len(pic)), data: pic})
	}
	ss.clip.mu.Lock()
	ss.clip.items = items
	ss.clip.mu.Unlock()
	return items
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
	if err != nil || !st.Mode().IsRegular() {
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
