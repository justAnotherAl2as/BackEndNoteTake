package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	markerName   = ".notetake-storage"
	maxFileBytes = 20 << 20
	minFreeBytes = 1 << 30
	storageID    = "storage_id"
)

// errStorage: notes can't be stored or read right now. Apps keep their copies and try again.
var errStorage = errors.New("the storage is not available right now")

// fileStore keeps the note files, on this machine or on a NAS. A file is named after the hash of its content and never
// changes. The marker proves that the right folder is there: without it, an unplugged NAS would look like an empty one.
type fileStore struct {
	folder, id string
	// Cleanup holds this alone. Everything that relies on a file being there holds it together with others.
	mu sync.RWMutex
}

func (c Config) filesFolder(data string) string {
	if c.FilesFolder != "" {
		return c.FilesFolder
	}
	return filepath.Join(data, "files")
}

// openFiles prepares the folder on the very first start. Later, it never creates a marker by itself.
func openFiles(ctx context.Context, store *Store, folder string) (*fileStore, error) {
	id, err := store.setting(ctx, storageID)
	if err != nil {
		return nil, err
	}
	if id == "" {
		if id, err = attachFiles(ctx, store, folder); err != nil {
			return nil, err
		}
	}
	return &fileStore{folder: folder, id: id}, nil
}

// attachFiles marks a folder as this server's storage. It refuses a folder that belongs to another server.
func attachFiles(ctx context.Context, store *Store, folder string) (string, error) {
	id, err := store.setting(ctx, storageID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	marker := filepath.Join(folder, markerName)
	switch content, err := os.ReadFile(marker); {
	case err == nil && id != "" && strings.TrimSpace(string(content)) == id:
		return id, nil
	case err == nil:
		return "", fmt.Errorf("%s belongs to another NoteTake server. Choose another folder", folder)
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	if id == "" {
		id = randomID()
		if err := store.putSetting(ctx, storageID, id); err != nil {
			return "", err
		}
	}
	return id, os.WriteFile(marker, []byte(id+"\n"), 0o600)
}

// check returns an error that wraps errStorage and says why, for the log.
func (f *fileStore) check() error {
	content, err := os.ReadFile(filepath.Join(f.folder, markerName))
	if err != nil {
		return fmt.Errorf("%w: %w", errStorage, err)
	}
	if strings.TrimSpace(string(content)) != f.id {
		return fmt.Errorf("%w: %s belongs to another server", errStorage, f.folder)
	}
	return nil
}

func (f *fileStore) checkSpace() error {
	if free, err := freeSpace(f.folder); err != nil {
		return fmt.Errorf("%w: %w", errStorage, err)
	} else if free < minFreeBytes {
		return fmt.Errorf("%w: less than 1 GB free in %s", errStorage, f.folder)
	}
	return nil
}

func (f *fileStore) path(student, hash string) string {
	return filepath.Join(f.folder, student, hash+".gz")
}

func (f *fileStore) has(student, hash string) bool {
	info, err := os.Stat(f.path(student, hash))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// put writes compressed content. When it returns without an error, the file is on the right disk.
func (f *fileStore) put(student, hash string, compressed []byte) error {
	if err := errors.Join(f.check(), f.checkSpace()); err != nil {
		return err
	}
	wrap := func(err error) error { return fmt.Errorf("%w: %w", errStorage, err) }
	folder := filepath.Join(f.folder, student)
	if err := os.Mkdir(folder, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return wrap(err)
	}
	temporary, err := os.CreateTemp(folder, "upload-*")
	if err != nil {
		return wrap(err)
	}
	defer os.Remove(temporary.Name()) // Does nothing after the rename.
	_, err = temporary.Write(compressed)
	if err == nil {
		err = temporary.Sync()
	}
	if err = errors.Join(err, temporary.Close()); err != nil {
		return wrap(err)
	}
	if err := os.Rename(temporary.Name(), f.path(student, hash)); err != nil {
		return wrap(err)
	}
	syncFolder(folder)
	return f.check() // The NAS may have gone away in between, and the file landed on the server's own disk.
}

// syncFolder makes a rename survive a power cut. Windows and some network folders can't do this.
func syncFolder(folder string) {
	if d, err := os.Open(folder); err == nil {
		d.Sync()
		d.Close()
	}
}

// pack checks that content is what the hash says, and returns it compressed.
func pack(content []byte, hash string) ([]byte, error) {
	sum := sha256.Sum256(content)
	if hex.EncodeToString(sum[:]) != hash {
		return nil, bad("hash", "", "the file arrived damaged")
	}
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(content); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// unpack reads a compressed upload, without letting a small one unfold into gigabytes.
func unpack(compressed []byte) ([]byte, error) {
	broken := bad("gzip", "", "the file could not be unpacked")
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, broken
	}
	content, err := io.ReadAll(io.LimitReader(r, maxFileBytes+1))
	if err != nil {
		return nil, broken
	}
	if len(content) > maxFileBytes {
		return nil, bad("too_big", "", "this is too big")
	}
	return content, nil
}

// clean deletes files that are in no version any more, and the folders of deleted accounts.
func (f *fileStore) clean(ctx context.Context, store *Store) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(); err != nil {
		return err
	}
	files, err := store.UnusedFiles(ctx)
	if err != nil {
		return err
	}
	for _, file := range files {
		// The record goes first. If the server stops in between, a file is left over, but none is ever missing.
		if err := store.ForgetFile(ctx, file); errors.Is(err, errNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.Remove(f.path(file.student, file.hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("cleanup: %v", err)
		}
	}
	folders, err := store.FoldersToErase(ctx)
	if err != nil {
		return err
	}
	for _, student := range folders {
		if !noteRules.MatchString(student) {
			return fmt.Errorf("refusing to erase the folder %q", student)
		}
		if err := os.RemoveAll(filepath.Join(f.folder, student)); err != nil {
			return err
		}
		if err := store.FolderErased(ctx, student); err != nil {
			return err
		}
	}
	return nil
}
