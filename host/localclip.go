package main

// This PC's own clipboard for the MyDesk window, so that copy and paste in a
// session work with files, folders and the right mouse button too, which a
// web page alone can't do. Only the process of the signed-in user serves it
// (the desktop app or service mode's front), never the SYSTEM helper: it
// reads whatever files the clipboard names.

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
)

const localClipChunk = 1 << 20 // largest body of one /data request

type localClip struct {
	mu    sync.Mutex
	items []clipItem // as last listed
	list  uint32     // the clipboard they are from
	id    int        // of the group being received
	grp   *clipGroup
	seq   uint32 // the clipboard when the group began
	f     *os.File
}

func (c *localClip) routes(mux *http.ServeMux, wrap func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /ui/api/clip", wrap(c.handleRead))
	mux.HandleFunc("GET /ui/api/clip/file/{n}", wrap(c.handleFile))
	mux.HandleFunc("POST /ui/api/clip/text", wrap(c.handleText))
	mux.HandleFunc("POST /ui/api/clip/begin", wrap(c.handleBegin))
	mux.HandleFunc("POST /ui/api/clip/{id}/file", wrap(c.receive(c.newFile)))
	mux.HandleFunc("POST /ui/api/clip/{id}/data", wrap(c.receive(c.data)))
	mux.HandleFunc("POST /ui/api/clip/{id}/commit", wrap(c.receive(c.commit)))
	mux.HandleFunc("POST /ui/api/clip/{id}/cancel", wrap(c.receive(func(*http.Request) (map[string]any, error) {
		c.drop()
		return map[string]any{}, nil
	})))
}

// handleRead: ?brief=1 gives only the number that changes with every copy.
func (c *localClip) handleRead(w http.ResponseWriter, r *http.Request) {
	seq := clipSeq()
	out := map[string]any{}
	if r.URL.Query().Get("brief") == "" && !clipConcealed() {
		out = readClip(true, listClip)
		if out["why"] != clipBusy {
			seq = clipReadSeq.Load()
		}
		if items, ok := out["files"].([]clipItem); ok {
			c.mu.Lock()
			c.items, c.list = items, seq
			c.mu.Unlock()
		}
	}
	out["seq"] = seq
	writeJSON(w, http.StatusOK, out)
}

// handleFile gives "len" bytes from "at" on of file n of the list read at "seq".
func (c *localClip) handleFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	n, err := strconv.Atoi(r.PathValue("n"))
	seq, err1 := strconv.ParseUint(q.Get("seq"), 10, 32)
	at, err2 := strconv.ParseInt(q.Get("at"), 10, 64)
	size, err3 := strconv.ParseInt(q.Get("len"), 10, 64)
	if errors.Join(err, err1, err2, err3) != nil || at < 0 || size < 0 {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	c.mu.Lock()
	items, list := c.items, c.list
	c.mu.Unlock()
	if n < 0 || n >= len(items) || uint32(seq) != list {
		writeErr(w, http.StatusNotFound, "something else was copied on this PC")
		return
	}
	var src io.ReaderAt = bytes.NewReader(items[n].data)
	if items[n].data == nil {
		f, err := os.Open(items[n].path)
		if err != nil {
			writeErr(w, http.StatusNotFound, "the file can't be opened")
			return
		}
		defer f.Close()
		src = f
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, io.NewSectionReader(src, at, size))
}

func (c *localClip) handleText(w http.ResponseWriter, r *http.Request) {
	var body struct{ Text string }
	r.Body = http.MaxBytesReader(w, r.Body, 8*maxClipboardChars)
	err := decodeBody(r, &body)
	if err == nil {
		err = setClipboardText(body.Text)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seq": clipSeq()})
}

// handleBegin: ?since= is the number an interrupted copy began with, when it starts over.
func (c *localClip) handleBegin(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop()
	g, err := newClipGroup()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	c.id++
	c.grp, c.seq = g, clipSeq()
	if n, err := strconv.ParseUint(r.URL.Query().Get("since"), 10, 32); err == nil {
		c.seq = uint32(n)
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": c.id, "seq": c.seq})
}

// drop forgets an unfinished group. Call with mu held.
func (c *localClip) drop() {
	if c.f != nil {
		c.f.Close()
		c.f = nil
	}
	if c.grp != nil {
		c.grp.drop()
		c.grp = nil
	}
}

// receive runs one step of the group named in the path; an error ends it.
func (c *localClip) receive(step func(r *http.Request) (map[string]any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, localClipChunk)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.grp == nil || r.PathValue("id") != strconv.Itoa(c.id) {
			writeErr(w, http.StatusConflict, "replaced by a newer copy")
			return
		}
		out, err := step(r)
		if err != nil {
			c.drop()
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func (c *localClip) newFile(r *http.Request) (map[string]any, error) {
	if err := c.closeFile(); err != nil {
		return nil, err
	}
	name, err := safeFileName(r.URL.Query().Get("name"))
	if err != nil {
		return nil, err
	}
	dir, err := subFolder(c.grp.dir, r.URL.Query().Get("sub"))
	if err != nil {
		return nil, err
	}
	f, p, err := createUnique(dir, name)
	if err != nil {
		return nil, err
	}
	c.f = f
	return map[string]any{}, c.grp.add(p)
}

func (c *localClip) data(r *http.Request) (map[string]any, error) {
	if c.f == nil {
		return nil, errors.New("no file")
	}
	_, err := io.Copy(c.f, r.Body)
	return map[string]any{}, err
}

func (c *localClip) closeFile() error {
	f := c.f
	c.f = nil
	if f == nil {
		return nil
	}
	return f.Close()
}

// commit puts the group on the clipboard, unless the user copied something
// else here in the meantime ("kept"). ?force=1: they asked for it, so it does anyway.
func (c *localClip) commit(r *http.Request) (map[string]any, error) {
	if err := c.closeFile(); err != nil {
		return nil, err
	}
	if r.URL.Query().Get("force") == "" && clipSeq() != c.seq {
		c.drop()
		return map[string]any{"kept": true}, nil
	}
	g := c.grp
	c.grp = nil
	if err := g.commit(); err != nil {
		return nil, err
	}
	return map[string]any{"seq": clipSeq()}, nil
}
