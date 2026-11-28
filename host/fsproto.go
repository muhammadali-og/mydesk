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
	fsWindow      = 8 // max unacked chunks in flight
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
}

type fsDownload struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	acked  int
	ackCh  chan struct{}
}

type fsState struct {
	mu        sync.Mutex
	uploads   map[uint32]*fsUpload
	downloads map[uint32]*fsDownload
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
			if m.N > d.acked {
				d.acked = m.N
			}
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
			u.f.Close()
			os.Remove(u.path)
			delete(ss.fs.uploads, m.Rid)
		}
		if d := ss.fs.downloads[m.Rid]; d != nil {
			d.cancel()
		}
		ss.fs.mu.Unlock()
	}
}

func (ss *session) startDownload(rid uint32, path string) {
	p, err := cleanAbs(path)
	if err != nil {
		ss.fsErr(rid, err.Error())
		return
	}
	f, err := os.Open(p)
	if err != nil {
		ss.fsErr(rid, "cannot open file")
		return
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		ss.fsErr(rid, "not a regular file")
		return
	}
	ctx, cancel := context.WithCancel(ss.ctx)
	d := &fsDownload{cancel: cancel, ackCh: make(chan struct{}, 1)}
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

	ss.srv.logf("download %s by %s", p, ss.info.Name)
	ss.sendJSON(map[string]any{"t": "fs_get_r", "rid": rid, "name": st.Name(), "size": st.Size()})
	go func() {
		defer f.Close()
		defer cancel()
		defer func() {
			ss.fs.mu.Lock()
			delete(ss.fs.downloads, rid)
			ss.fs.mu.Unlock()
		}()
		buf := make([]byte, fsChunkSize)
		sent := 0
		for {
			n, rerr := io.ReadFull(f, buf)
			if n > 0 {
				if !d.waitWindow(ctx, sent) {
					if ctx.Err() == nil {
						ss.fsErr(rid, "transfer stalled")
					}
					return
				}
				if err := ss.tr.SendChunk(ctx, rid, buf[:n]); err != nil {
					return
				}
				sent++
			}
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				ss.sendJSON(map[string]any{"t": "fs_end", "rid": rid})
				return
			}
			if rerr != nil {
				ss.fsErr(rid, "read error")
				return
			}
		}
	}()
}

// waitWindow blocks until fewer than fsWindow chunks are unacknowledged.
func (d *fsDownload) waitWindow(ctx context.Context, sent int) bool {
	timeout := time.NewTimer(fsAckTimeout)
	defer timeout.Stop()
	for {
		d.mu.Lock()
		inflight := sent - d.acked
		d.mu.Unlock()
		if inflight < fsWindow {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-timeout.C:
			return false
		case <-d.ackCh:
		}
	}
}

func (ss *session) startUpload(m *clientMsg) {
	dir, err := cleanAbs(m.Dir)
	if err != nil {
		ss.fsErr(m.Rid, err.Error())
		return
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		ss.fsErr(m.Rid, "target folder does not exist")
		return
	}
	name, err := safeFileName(m.Name)
	if err != nil {
		ss.fsErr(m.Rid, err.Error())
		return
	}
	if m.Size < 0 || m.Size > maxUploadBytes {
		ss.fsErr(m.Rid, "file too large")
		return
	}
	ss.fs.mu.Lock()
	defer ss.fs.mu.Unlock()
	if ss.fs.uploads == nil {
		ss.fs.uploads = map[uint32]*fsUpload{}
	}
	if len(ss.fs.uploads) >= fsMaxTransfer || ss.fs.uploads[m.Rid] != nil {
		ss.fsErr(m.Rid, "too many transfers")
		return
	}
	f, p, err := createUnique(dir, name)
	if err != nil {
		ss.fsErr(m.Rid, "cannot create file: "+err.Error())
		return
	}
	ss.fs.uploads[m.Rid] = &fsUpload{f: f, path: p, size: m.Size}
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
		u.f.Close()
		os.Remove(u.path)
		delete(ss.fs.uploads, rid)
		ss.fs.mu.Unlock()
		ss.fsErr(rid, "more data than announced")
		return
	}
	_, err := u.f.Write(data)
	if err != nil {
		u.f.Close()
		os.Remove(u.path)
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
		os.Remove(u.path)
		ss.fsErr(rid, "upload incomplete")
		return
	}
	u.finished = true
	ss.sendJSON(map[string]any{"t": "fs_done", "rid": rid, "path": u.path, "name": filepath.Base(u.path)})
}
