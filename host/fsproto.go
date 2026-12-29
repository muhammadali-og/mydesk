package main

// File manager over the session channel (docs/PROTOCOL_V2.md B4: fs_*).

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	fsChunkSize   = 256 << 10
	fsAckTimeout  = 60 * time.Second
	fsMaxTransfer = 4
)

type fsUpload struct {
	f        *os.File
	path     string
	size     int64
	written  int64
	chunks   int
	finished bool
	clip     bool // goes on the clipboard when complete (clipfiles.go)
	more     bool // ... together with the files that follow
}

// abort drops an unfinished upload and its partial file.
func (ss *session) abort(u *fsUpload) {
	u.f.Close()
	os.Remove(u.path)
	if u.clip {
		ss.clipDone("", false, false)
	}
}

type fsDownload struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	pace   filePace
	ackCh  chan struct{}
}

type fsState struct {
	mu        sync.Mutex
	uploads   map[uint32]*fsUpload
	downloads map[uint32]*fsDownload
}

// dropFiles stops all transfers and removes what is unfinished.
func (ss *session) dropFiles() {
	ss.fs.cleanup()
	ss.clipDone("", false, false)
}

func (st *fsState) cleanup() {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, u := range st.uploads {
		u.f.Close()
		if !u.finished {
			os.Remove(u.path)
		}
	}
	for _, d := range st.downloads {
		d.cancel()
	}
	st.uploads, st.downloads = nil, nil
}

func (ss *session) fsErr(rid uint32, msg string) {
	ss.sendJSON(map[string]any{"t": "fs_err", "rid": rid, "error": msg})
}

func (ss *session) handleFS(m *clientMsg) {
	switch m.T {
	case "fs_list":
		l, err := listDir(m.Path)
		if err != nil {
			ss.fsErr(m.Rid, err.Error())
			return
		}
		ss.sendJSON(map[string]any{"t": "fs_list_r", "rid": m.Rid, "path": l.Path, "parent": l.Parent, "entries": l.Entries})
	case "fs_get":
		ss.startDownload(m.Rid, m.Path)
	case "fs_ack":
		ss.fs.mu.Lock()
		d := ss.fs.downloads[m.Rid]
		ss.fs.mu.Unlock()
		if d != nil {
			d.mu.Lock()
			d.pace.ack(time.Now(), m.N)
			d.mu.Unlock()
			select {
			case d.ackCh <- struct{}{}:
			default:
			}
		}
	case "fs_put":
		ss.startUpload(m)
	case "fs_end":
		ss.finishUpload(m.Rid)
	case "fs_cancel":
		ss.fs.mu.Lock()
		if u := ss.fs.uploads[m.Rid]; u != nil {
			ss.abort(u)
			delete(ss.fs.uploads, m.Rid)
		} else if m.Rid == ss.clip.last { // that file is complete, but the rest of its group won't follow
			ss.clipDone("", false, false)
		}
		if d := ss.fs.downloads[m.Rid]; d != nil {
			d.cancel()
		}
		ss.fs.mu.Unlock()
	}
}

func (ss *session) startDownload(rid uint32, path string) {
	f, name, size, err := ss.openDownload(path)
	if err != nil {
		ss.fsErr(rid, err.Error())
		return
	}
	ctx, cancel := context.WithCancel(ss.ctx)
	d := &fsDownload{cancel: cancel, pace: newFilePace(), ackCh: make(chan struct{}, 1)}
	ss.fs.mu.Lock()
	if ss.fs.downloads == nil {
		ss.fs.downloads = map[uint32]*fsDownload{}
	}
	if len(ss.fs.downloads) >= fsMaxTransfer || ss.fs.downloads[rid] != nil {
		ss.fs.mu.Unlock()
		f.Close()
		cancel()
		ss.fsErr(rid, "too many transfers")
		return
	}
	ss.fs.downloads[rid] = d
	ss.fs.mu.Unlock()

	ss.sendJSON(map[string]any{"t": "fs_get_r", "rid": rid, "name": name, "size": size})
	go func() {
		defer f.Close()
		defer cancel()
		defer func() {
			ss.fs.mu.Lock()
			delete(ss.fs.downloads, rid)
			ss.fs.mu.Unlock()
		}()
		buf := make([]byte, fsChunkSize)
		for {
			size, ok := d.waitWindow(ctx)
			if !ok {
				if ctx.Err() == nil {
					ss.fsErr(rid, "transfer stalled")
				}
				return
			}
			n, rerr := io.ReadFull(f, buf[:size])
			if n > 0 {
				d.mu.Lock()
				d.pace.send(time.Now(), n)
				d.mu.Unlock()
				if err := ss.tr.SendChunk(ctx, rid, buf[:n]); err != nil {
					return
				}
			}
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				ss.sendJSON(map[string]any{"t": "fs_end", "rid": rid})
				return
			}
			if rerr != nil {
				ss.fsErr(rid, "it could not be read there (is it only in OneDrive?)")
				return
			}
		}
	}()
}

// waitWindow blocks until more may be sent, and says how much.
func (d *fsDownload) waitWindow(ctx context.Context) (size int, ok bool) {
	timeout := time.NewTimer(fsAckTimeout)
	defer timeout.Stop()
	for {
		d.mu.Lock()
		full, size := d.pace.full(), d.pace.chunk()
		d.mu.Unlock()
		if !full {
			return size, true
		}
		select {
		case <-ctx.Done():
			return 0, false
		case <-timeout.C:
			return 0, false
		case <-d.ackCh:
		}
	}
}

func (ss *session) startUpload(m *clientMsg) {
	clip := m.Dir == clipPath
	fail := func(msg string) {
		if clip { // the rest of its group won't follow
			ss.clipDone("", false, false)
		}
		ss.fsErr(m.Rid, msg)
	}
	var dir string
	var err error
	switch {
	case clip:
		dir, err = ss.clipFolder()
	case m.Dir == "@downloads":
		dir, err = userDownloadsDir()
	default:
		dir, err = cleanAbs(m.Dir)
	}
	if err != nil {
		fail(err.Error())
		return
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		fail("target folder does not exist")
		return
	}
	if dir, err = subFolder(dir, m.Sub); err != nil {
		fail("cannot create folder: " + err.Error())
		return
	}
	name, err := safeFileName(m.Name)
	if err != nil {
		fail(err.Error())
		return
	}
	if m.Size < 0 || m.Size > maxUploadBytes {
		fail("file too large")
		return
	}
	ss.fs.mu.Lock()
	defer ss.fs.mu.Unlock()
	if ss.fs.uploads == nil {
		ss.fs.uploads = map[uint32]*fsUpload{}
	}
	if len(ss.fs.uploads) >= fsMaxTransfer || ss.fs.uploads[m.Rid] != nil {
		fail("too many transfers")
		return
	}
	f, p, err := createUnique(dir, name)
	if err != nil {
		fail("cannot create file: " + err.Error())
		return
	}
	ss.fs.uploads[m.Rid] = &fsUpload{f: f, path: p, size: m.Size, clip: clip, more: m.More}
	ss.srv.logf("upload %s by %s", p, ss.info.Name)
	ss.sendJSON(map[string]any{"t": "fs_put_r", "rid": m.Rid, "path": p})
}

func (ss *session) handleUploadChunk(data []byte) {
	if len(data) < 4 || !ss.permissions().Files {
		return
	}
	rid := binary.LittleEndian.Uint32(data)
	data = data[4:]
	ss.fs.mu.Lock()
	u := ss.fs.uploads[rid]
	if u == nil {
		ss.fs.mu.Unlock()
		return
	}
	if u.written+int64(len(data)) > u.size {
		ss.abort(u)
		delete(ss.fs.uploads, rid)
		ss.fs.mu.Unlock()
		ss.fsErr(rid, "more data than announced")
		return
	}
	_, err := u.f.Write(data)
	if err != nil {
		ss.abort(u)
		delete(ss.fs.uploads, rid)
		ss.fs.mu.Unlock()
		ss.fsErr(rid, "write failed: "+err.Error())
		return
	}
	u.written += int64(len(data))
	u.chunks++
	n := u.chunks
	ss.fs.mu.Unlock()
	ss.sendJSON(map[string]any{"t": "fs_ack", "rid": rid, "n": n})
}

func (ss *session) finishUpload(rid uint32) {
	ss.fs.mu.Lock()
	u := ss.fs.uploads[rid]
	if u == nil {
		ss.fs.mu.Unlock()
		return
	}
	delete(ss.fs.uploads, rid)
	ss.fs.mu.Unlock()
	err := u.f.Close()
	if err != nil || u.written != u.size {
		ss.abort(u)
		ss.fsErr(rid, "upload incomplete")
		return
	}
	if u.clip {
		ss.clip.last = rid
		if err := ss.clipDone(u.path, u.more, true); err != nil {
			ss.fsErr(rid, err.Error())
			return
		}
	}
	u.finished = true
	ss.sendJSON(map[string]any{"t": "fs_done", "rid": rid, "path": u.path, "name": filepath.Base(u.path)})
}
