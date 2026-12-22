package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// uploadSlots limits how many files are held in memory at once.
var uploadSlots = make(chan struct{}, 16)

// slowTransfer gives large files more time than other requests, for slow connections.
const slowTransfer = 15 * time.Minute

func noteID(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if !noteRules.MatchString(id) {
		return "", bad("note_id", "", "this is not a note ID")
	}
	return id, nil
}

// listNotes is what apps ask every minute. If nothing changed since they last asked, the answer is empty.
func (s *server) listNotes(w http.ResponseWriter, r *http.Request, me session) (any, error) {
	list, err := s.store.Notes(r.Context(), me.student)
	if err != nil {
		return nil, err
	}
	content, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(content)
	tag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("ETag", tag)
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return answered{}, nil
	}
	return list, nil
}

func (s *server) saveNote(w http.ResponseWriter, r *http.Request, me session) (any, error) {
	id, err := noteID(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Base        string
		Files       []FileRef
		EditedAgo   int64
		HistoryOnly bool
		KeepOld     bool
	}
	if err := readLargeJSON(w, r, &in); err != nil {
		return nil, err
	}
	if err := checkFiles(in.Files); err != nil {
		return nil, err
	}
	s.files.mu.RLock()
	defer s.files.mu.RUnlock()
	if err := s.files.check(); err != nil {
		return nil, err
	}
	if gone := s.goneFromDisk(me.student, in.Files); len(gone) > 0 {
		return nil, &missingError{gone}
	}
	return s.store.SaveVersion(r.Context(), me, id, SaveVersion{in.Base, in.Files, in.EditedAgo, in.HistoryOnly, in.KeepOld, false})
}

// goneFromDisk finds files that are not on the disk, whatever the database says, such as after the NAS was restored
// from an older backup. Devices then upload them again.
func (s *server) goneFromDisk(student string, files []FileRef) []string {
	var gone []string
	seen := map[string]bool{}
	for _, f := range files {
		if !seen[f.Hash] && !s.files.has(student, f.Hash) {
			gone = append(gone, f.Hash)
		}
		seen[f.Hash] = true
	}
	return gone
}

// deleteNote works without the storage and when the account is full.
func (s *server) deleteNote(_ http.ResponseWriter, r *http.Request, me session) (any, error) {
	id, err := noteID(r)
	if err != nil {
		return nil, err
	}
	return s.store.SaveVersion(r.Context(), me, id, SaveVersion{Base: r.URL.Query().Get("base"), Delete: true})
}

func (s *server) listVersions(_ http.ResponseWriter, r *http.Request, me session) (any, error) {
	id, err := noteID(r)
	if err != nil {
		return nil, err
	}
	return s.store.Versions(r.Context(), me.student, id)
}

func (s *server) versionFiles(_ http.ResponseWriter, r *http.Request, me session) (any, error) {
	id, err := noteID(r)
	if err != nil {
		return nil, err
	}
	return s.store.VersionFiles(r.Context(), me.student, id, r.PathValue("version"))
}

func (s *server) forgetHistory(_ http.ResponseWriter, r *http.Request, me session) (any, error) {
	id, err := noteID(r)
	if err != nil {
		return nil, err
	}
	return nil, s.store.ForgetHistory(r.Context(), me.student, id)
}

func (s *server) missingFiles(w http.ResponseWriter, r *http.Request, me session) (any, error) {
	var in struct{ Hashes []string }
	if err := readLargeJSON(w, r, &in); err != nil {
		return nil, err
	}
	if len(in.Hashes) > maxFiles {
		return nil, bad("files", "", "too many files at once")
	}
	files := make([]FileRef, len(in.Hashes))
	for i, hash := range in.Hashes {
		if !hashRules.MatchString(hash) {
			return nil, bad("files", "", "a hash is not valid")
		}
		files[i].Hash = hash
	}
	s.files.mu.RLock()
	defer s.files.mu.RUnlock()
	if err := s.files.check(); err != nil {
		return nil, err
	}
	missing, err := s.store.WantFiles(r.Context(), me.student, files)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, hash := range missing {
		known[hash] = true
	}
	for _, hash := range s.goneFromDisk(me.student, files) {
		if !known[hash] {
			missing = append(missing, hash)
		}
	}
	return map[string]any{"missing": missing}, nil
}

func (s *server) putFile(w http.ResponseWriter, r *http.Request, me session) (any, error) {
	hash := r.PathValue("hash")
	if !hashRules.MatchString(hash) {
		return nil, bad("files", "", "a hash is not valid")
	}
	select {
	case uploadSlots <- struct{}{}:
		defer func() { <-uploadSlots }()
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	slow := http.NewResponseController(w)
	slow.SetReadDeadline(time.Now().Add(slowTransfer))
	slow.SetWriteDeadline(time.Now().Add(slowTransfer + time.Minute))
	content, err := readBody(w, r, maxFileBytes)
	if err != nil {
		return nil, err
	}
	if r.Header.Get("Content-Encoding") == "gzip" {
		if content, err = unpack(content); err != nil {
			return nil, err
		}
	}
	compressed, err := pack(content, hash)
	if err != nil {
		return nil, err
	}
	size := int64(len(compressed))
	s.files.mu.RLock()
	defer s.files.mu.RUnlock()
	if err := s.store.RoomFor(r.Context(), me.student, hash, size); err != nil {
		return nil, err
	}
	if !s.files.has(me.student, hash) {
		if err := s.files.put(me.student, hash, compressed); err != nil {
			return nil, err
		}
	} else if err := s.files.check(); err != nil {
		return nil, err
	}
	return nil, s.store.AddFile(r.Context(), me.student, hash, size)
}

func (s *server) getFile(w http.ResponseWriter, r *http.Request, me session) (any, error) {
	hash := r.PathValue("hash")
	if !hashRules.MatchString(hash) {
		return nil, errNotFound
	}
	known, err := s.store.HasFile(r.Context(), me.student, hash)
	if err != nil {
		return nil, err
	}
	if !known {
		return nil, errNotFound
	}
	s.files.mu.RLock()
	file, err := os.Open(s.files.path(me.student, hash))
	s.files.mu.RUnlock()
	if err != nil {
		// Never "not found": an app could take that as "this note is gone".
		if problem := s.files.check(); problem != nil {
			return nil, problem
		}
		return nil, errors.Join(errFileLost, err)
	}
	defer file.Close()
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(slowTransfer))
	var content io.Reader = file
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("Vary", "Accept-Encoding")
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		if info, err := file.Stat(); err == nil {
			h.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		}
		h.Set("Content-Encoding", "gzip")
	} else if content, err = gzip.NewReader(file); err != nil {
		return nil, errors.Join(errFileLost, err)
	}
	if _, err := io.Copy(w, content); err != nil {
		panic(http.ErrAbortHandler) // Too late for an error answer. Breaking off tells the app that the file is not complete.
	}
	return answered{}, nil
}
