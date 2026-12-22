package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const maxUploadBytes = 4 << 30 // 4 GiB per request

type fileEntry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
}

type fileListing struct {
	Path    string      `json:"path"`
	Parent  *string     `json:"parent"`
	Entries []fileEntry `json:"entries"`
}

// cleanAbs validates a client-supplied path: it must be absolute.
func cleanAbs(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) {
		return "", errors.New("path required")
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return "", errors.New("path must be absolute")
	}
	// Local drives only: a network (\\server\share) or device (\\?\) path would make
	// Windows sign in to that server as the PC's user and hand it the login hash.
	if v := filepath.VolumeName(p); len(v) != 2 || v[1] != ':' {
		return "", errors.New("only paths on this PC's drives are allowed")
	}
	return p, nil
}

func listDir(p string) (*fileListing, error) {
	if p == "" {
		out := &fileListing{Path: "", Entries: []fileEntry{}}
		for _, d := range listDrives() {
			out.Entries = append(out.Entries, fileEntry{Name: d, Dir: true})
		}
		return out, nil
	}
	p, err := cleanAbs(p)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	out := &fileListing{Path: p, Entries: make([]fileEntry, 0, len(ents))}
	parent := filepath.Dir(p)
	if parent == p { // drive root -> drive list
		parent = ""
	}
	out.Parent = &parent
	for _, e := range ents {
		info, err := e.Info()
		if err != nil {
			continue
		}
		out.Entries = append(out.Entries, fileEntry{
			Name: e.Name(), Dir: e.IsDir(), Size: info.Size(), MTime: info.ModTime().Unix(),
		})
	}
	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.Dir != b.Dir {
			return a.Dir
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	return out, nil
}

// safeFileName strips directories and characters Windows forbids (including
// ':' which would create an alternate data stream).
func safeFileName(name string) (string, error) {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	var b strings.Builder
	for _, r := range name {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			b.WriteRune('_')
			continue
		}
		b.WriteRune(r)
	}
	name = strings.TrimRight(strings.TrimSpace(b.String()), ". ")
	if name == "" || name == "." || name == ".." {
		return "", errors.New("invalid file name")
	}
	if isReservedName(name) {
		name = "_" + name
	}
	if r := []rune(name); len(r) > 200 {
		ext := []rune(filepath.Ext(name))
		if len(ext) > 20 {
			ext = nil
		}
		name = string(r[:200-len(ext)]) + string(ext)
	}
	return name, nil
}

// subFolder makes the folder sub ("Photos/2026", from the other side) in dir.
func subFolder(dir, sub string) (string, error) {
	if sub == "" {
		return dir, nil
	}
	parts := strings.Split(sub, "/")
	if len(parts) > 64 {
		return "", errors.New("too many folders inside each other")
	}
	for _, p := range parts {
		name, err := safeFileName(p)
		if err != nil {
			return "", err
		}
		dir = filepath.Join(dir, name)
	}
	return dir, os.MkdirAll(dir, 0o755)
}

// isReservedName reports Windows device names (CON, NUL, COM1, aux.txt ...).
func isReservedName(name string) bool {
	base := strings.ToUpper(strings.SplitN(name, ".", 2)[0])
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) &&
		base[3] >= '0' && base[3] <= '9' {
		return true
	}
	return false
}

// createUnique creates dir/name, adding " (n)" before the extension if taken.
func createUnique(dir, name string) (*os.File, string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 0; i < 1000; i++ {
		n := name
		if i > 0 {
			n = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		p := filepath.Join(dir, n)
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, p, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", errors.New("too many files with that name")
}

func (s *server) handleFiles(w http.ResponseWriter, r *http.Request) {
	l, err := listDir(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, l)
}

func (s *server) handleDownload(w http.ResponseWriter, r *http.Request) {
	p, err := cleanAbs(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := os.Open(p)
	if err != nil {
		writeErr(w, http.StatusNotFound, "cannot open file")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		writeErr(w, http.StatusBadRequest, "not a regular file")
		return
	}
	s.logf("download %s by %s", p, clientIP(r))
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(st.Name()))
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", st.ModTime(), f)
}

func (s *server) handleUpload(w http.ResponseWriter, r *http.Request) {
	dir, err := cleanAbs(r.URL.Query().Get("dir"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		writeErr(w, http.StatusBadRequest, "target folder does not exist")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}
	saved := []string{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, "upload interrupted")
			return
		}
		if part.FormName() != "file" || part.FileName() == "" {
			part.Close()
			continue
		}
		name, err := safeFileName(part.FileName())
		if err != nil {
			part.Close()
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		f, p, err := createUnique(dir, name)
		if err != nil {
			part.Close()
			writeErr(w, http.StatusInternalServerError, "cannot create file: "+err.Error())
			return
		}
		_, cpErr := io.Copy(f, part)
		closeErr := f.Close()
		part.Close()
		if cpErr != nil || closeErr != nil {
			os.Remove(p)
			writeErr(w, http.StatusBadRequest, "upload failed")
			return
		}
		saved = append(saved, p)
		s.logf("upload %s by %s", p, clientIP(r))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "saved": saved})
}
