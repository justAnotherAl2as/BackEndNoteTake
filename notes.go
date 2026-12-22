package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The rules in this file come from "Syncing" in docs/BACKEND.md of the NoteTake repo.

const (
	maxFiles       = 2001 // note.json and 2,000 pages
	draftTime      = 10 * time.Minute
	fullHistory    = 30 * 24 * time.Hour
	weeklyHistory  = 365 * 24 * time.Hour
	unusedFileLife = 15 * 24 * time.Hour // Longer than database backups are kept, so each backup finds its files.
	unsentFileLife = 24 * time.Hour      // For uploads that never became part of a version.
)

var (
	hashRules = regexp.MustCompile(`^[0-9a-f]{64}$`)
	noteRules = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	// Devices use these names as paths, so nothing that could leave the note's folder is allowed.
	nameRules = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*(/[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*)?$`)
	errFull   = errors.New("the storage limit is reached")
)

type FileRef struct {
	Name string `json:"name"` // Such as "note.json" or "pages/<id>.json".
	Hash string `json:"hash"` // SHA-256 of the uncompressed content.
}

type Version struct {
	Number    int64  `json:"number"`
	ID        string `json:"id"`
	Kind      string `json:"kind"` // "normal", "conflict" (kept, but never current) or "deleted".
	Device    string `json:"device"`
	EditedAt  int64  `json:"editedAt"`
	CreatedAt int64  `json:"createdAt"`
}

type NoteState struct {
	NoteID string `json:"noteId"`
	Version
}

// changedError: the note is not at the version the device started from. Current is nil if the server has no such note.
type changedError struct{ Current *Version }

func (*changedError) Error() string { return "the note was changed by another device" }

// missingError: these files have to be uploaded before the version can be saved.
type missingError struct{ Hashes []string }

func (*missingError) Error() string { return "some files are missing on the server" }

// versionID depends only on the content, so equal copies have equal IDs on every device. Numbers can't do that:
// after a restored backup, the same number can mean something else.
func versionID(files []FileRef) string {
	lines := make([]string, len(files))
	for i, f := range files {
		lines[i] = f.Name + "\n" + f.Hash + "\n"
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "")))
	return hex.EncodeToString(sum[:])
}

func checkFiles(files []FileRef) error {
	if len(files) == 0 || len(files) > maxFiles {
		return bad("files", "", fmt.Sprintf("a note has 1 to %d files", maxFiles))
	}
	seen := map[string]bool{}
	for _, f := range files {
		if len(f.Name) > 100 || !nameRules.MatchString(f.Name) || !hashRules.MatchString(f.Hash) {
			return bad("files", "", "a file name or hash is not valid")
		}
		name := strings.ToLower(f.Name) // Windows can't keep "a.json" and "A.json" apart.
		if seen[name] {
			return bad("files", "", "a file name is used twice")
		}
		seen[name] = true
	}
	return nil
}

const versionColumns = "v.number, v.hash, v.kind, v.device_name, v.edited_at, v.created_at"

func (v *Version) targets() []any {
	return []any{&v.Number, &v.ID, &v.Kind, &v.Device, &v.EditedAt, &v.CreatedAt}
}

type SaveVersion struct {
	Base        string    // The version ID the device started from. Empty for a new note.
	Files       []FileRef // Empty only when Delete is set.
	EditedAgo   int64     // Seconds since the last edit. Device clocks can be wrong, so devices don't send a time.
	HistoryOnly bool      // Keep this copy without making it current, for conflicts.
	KeepOld     bool      // The replaced version was replaced on purpose, so it is no draft.
	Delete      bool
}

// SaveVersion stores a new version, or changes nothing. Saving what is already current succeeds without a new version,
// so a device can repeat a request whose answer got lost.
func (s *Store) SaveVersion(ctx context.Context, me session, noteID string, in SaveVersion) (Version, error) {
	now := s.now()
	v := Version{ID: versionID(in.Files), Kind: "normal", CreatedAt: now.Unix(), EditedAt: now.Unix() - min(max(in.EditedAgo, 0), now.Unix())}
	if in.Delete {
		v.Kind = "deleted"
	} else if in.HistoryOnly {
		v.Kind = "conflict"
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		var old Version
		var oldDevice string
		err := tx.QueryRow("SELECT "+versionColumns+", v.device_id FROM notes n JOIN versions v ON v.student_id = n.student_id AND v.note_id = n.id AND v.number = n.current WHERE n.student_id = ? AND n.id = ?",
			me.student, noteID).Scan(append(old.targets(), &oldDevice)...)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch {
		case exists && old.ID == v.ID:
			v = old
			return nil
		case !exists && (in.Base != "" || in.HistoryOnly || in.Delete):
			return &changedError{}
		case exists && !in.HistoryOnly && in.Base != old.ID:
			return &changedError{&old}
		}
		if err := tx.QueryRow("SELECT name FROM devices WHERE id = ? AND student_id = ?", me.device, me.student).Scan(&v.Device); errors.Is(err, sql.ErrNoRows) {
			return errSignedOut
		} else if err != nil {
			return err
		}
		if missing, err := missingFiles(tx, me.student, in.Files); err != nil {
			return err
		} else if len(missing) > 0 {
			return &missingError{missing}
		}
		before, limit, err := spaceUsed(tx, me.student)
		if err != nil {
			return err
		}

		if exists {
			if err := tx.QueryRow("SELECT MAX(number) + 1 FROM versions WHERE student_id = ? AND note_id = ?", me.student, noteID).Scan(&v.Number); err != nil {
				return err
			}
		} else {
			v.Number = 1
			if _, err := tx.Exec("INSERT INTO notes (student_id, id, current) VALUES (?, ?, 1)", me.student, noteID); err != nil {
				return err
			}
		}
		if in.HistoryOnly {
			// While a conflict waits for an answer, only this device's latest copy matters.
			if _, err := tx.Exec("DELETE FROM versions WHERE student_id = ? AND note_id = ? AND kind = 'conflict' AND device_id = ? AND base = ?",
				me.student, noteID, me.device, in.Base); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("INSERT INTO versions (student_id, note_id, number, hash, kind, base, device_id, device_name, edited_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			me.student, noteID, v.Number, v.ID, v.Kind, in.Base, me.device, v.Device, v.EditedAt, v.CreatedAt); err != nil {
			return err
		}
		for _, f := range in.Files {
			if _, err := tx.Exec("INSERT INTO version_files (student_id, note_id, number, name, hash) VALUES (?, ?, ?, ?, ?)",
				me.student, noteID, v.Number, f.Name, f.Hash); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE files SET was_used = 1, idle_since = 0 WHERE student_id = ? AND hash = ?", me.student, f.Hash); err != nil {
				return err
			}
		}
		if !in.HistoryOnly {
			if _, err := tx.Exec("UPDATE notes SET current = ? WHERE student_id = ? AND id = ?", v.Number, me.student, noteID); err != nil {
				return err
			}
			if exists && !in.Delete && !in.KeepOld && old.Kind == "normal" && oldDevice == me.device {
				if err := dropDraft(tx, me, noteID, old); err != nil {
					return err
				}
			}
		}
		if err := markIdle(tx, now); err != nil {
			return err
		}
		after, _, err := spaceUsed(tx, me.student)
		if err == nil && after > limit && after > before && !in.Delete {
			err = errFull
		}
		return err
	})
	if err != nil {
		return Version{}, err
	}
	return v, nil
}

// dropDraft removes the version that was just replaced if it is less than 10 minutes newer than the one before it.
// Only while the same device keeps writing: another device's work always stays in the history.
func dropDraft(tx *sql.Tx, me session, noteID string, old Version) error {
	var before int64
	var device string
	err := tx.QueryRow("SELECT created_at, device_id FROM versions WHERE student_id = ? AND note_id = ? AND kind = 'normal' AND number < ? ORDER BY number DESC LIMIT 1",
		me.student, noteID, old.Number).Scan(&before, &device)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || device != me.device || old.CreatedAt-before >= int64(draftTime.Seconds()) {
		return err
	}
	_, err = tx.Exec("DELETE FROM versions WHERE student_id = ? AND note_id = ? AND number = ?", me.student, noteID, old.Number)
	return err
}

// thinHistory: everything for 30 days, then one version per week for a year. Trash is emptied after 30 days, but the
// note stays recorded as deleted, so a device that was offline for months does not bring it back.
func thinHistory(tx *sql.Tx, now time.Time) error {
	const old = "DELETE FROM versions AS v WHERE EXISTS (SELECT 1 FROM notes n WHERE n.student_id = v.student_id AND n.id = v.note_id AND n.current <> v.number"
	const week = 7 * 24 * 60 * 60
	if _, err := tx.Exec(old+`) AND v.created_at < ?1 AND (v.kind = 'conflict' OR v.created_at < ?2 OR EXISTS (
			SELECT 1 FROM versions w JOIN notes n ON n.student_id = w.student_id AND n.id = w.note_id
			WHERE w.student_id = v.student_id AND w.note_id = v.note_id AND w.kind = v.kind AND w.number > v.number
				AND w.number <> n.current AND w.created_at / ?3 = v.created_at / ?3))`,
		now.Add(-fullHistory).Unix(), now.Add(-weeklyHistory).Unix(), week); err != nil {
		return err
	}
	if _, err := tx.Exec(old+` AND EXISTS (SELECT 1 FROM versions c WHERE c.student_id = n.student_id AND c.note_id = n.id
			AND c.number = n.current AND c.kind = 'deleted' AND c.created_at < ?))`, now.Add(-fullHistory).Unix()); err != nil {
		return err
	}
	return markIdle(tx, now)
}

// markIdle notes since when files are in no version any more.
func markIdle(tx *sql.Tx, now time.Time) error {
	_, err := tx.Exec(`UPDATE files AS f SET idle_since = ? WHERE f.idle_since = 0
		AND NOT EXISTS (SELECT 1 FROM version_files v WHERE v.student_id = f.student_id AND v.hash = f.hash)`, now.Unix())
	return err
}

// spaceUsed is what counts towards the limit: files in any version, and uploads waiting to become part of one.
func spaceUsed(tx *sql.Tx, student string) (used, limit int64, err error) {
	err = tx.QueryRow("SELECT s.limit_bytes, (SELECT COALESCE(SUM(size), 0) FROM files f WHERE f.student_id = s.id AND (f.idle_since = 0 OR f.was_used = 0)) FROM students s WHERE s.id = ?",
		student).Scan(&limit, &used)
	return
}

func missingFiles(tx *sql.Tx, student string, files []FileRef) ([]string, error) {
	missing := []string{}
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f.Hash] {
			continue
		}
		seen[f.Hash] = true
		var known bool
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM files WHERE student_id = ? AND hash = ?)", student, f.Hash).Scan(&known); err != nil {
			return nil, err
		}
		if !known {
			missing = append(missing, f.Hash)
		}
	}
	return missing, nil
}

// WantFiles returns the files the server does not have. Those it has are safe from cleanup for another day.
func (s *Store) WantFiles(ctx context.Context, student string, files []FileRef) (missing []string, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		if missing, err = missingFiles(tx, student, files); err != nil {
			return err
		}
		for _, f := range files {
			if _, err := tx.Exec("UPDATE files SET idle_since = ? WHERE student_id = ? AND hash = ? AND idle_since <> 0", s.now().Unix(), student, f.Hash); err != nil {
				return err
			}
		}
		return nil
	})
	return
}

// RoomFor checks the limit before a file is written. Files that wait for cleanup don't count towards the limit, but
// an account can never take more than twice its limit on disk.
func (s *Store) RoomFor(ctx context.Context, student, hash string, size int64) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var known bool
		var onDisk int64
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM files WHERE student_id = ?1 AND hash = ?2), (SELECT COALESCE(SUM(size), 0) FROM files WHERE student_id = ?1)",
			student, hash).Scan(&known, &onDisk); err != nil {
			return err
		}
		used, limit, err := spaceUsed(tx, student)
		if err == nil && !known && (used+size > limit || onDisk+size > 2*limit) {
			err = errFull
		}
		return err
	})
}

// AddFile records a file that is safely on disk.
func (s *Store) AddFile(ctx context.Context, student, hash string, size int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO files (student_id, hash, size, idle_since) VALUES (?1, ?2, ?3, ?4)
		ON CONFLICT DO UPDATE SET idle_since = CASE WHEN idle_since = 0 THEN 0 ELSE excluded.idle_since END`, student, hash, size, s.now().Unix())
	return err
}

func (s *Store) HasFile(ctx context.Context, student, hash string) (known bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM files WHERE student_id = ? AND hash = ?)", student, hash).Scan(&known)
	return
}

// Notes lists the current version of every note, deleted ones included.
func (s *Store) Notes(ctx context.Context, student string) ([]NoteState, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT n.id, "+versionColumns+" FROM notes n JOIN versions v ON v.student_id = n.student_id AND v.note_id = n.id AND v.number = n.current WHERE n.student_id = ? ORDER BY n.id", student)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []NoteState{}
	for rows.Next() {
		var n NoteState
		if err := rows.Scan(append([]any{&n.NoteID}, n.targets()...)...); err != nil {
			return nil, err
		}
		list = append(list, n)
	}
	return list, rows.Err()
}

// Versions lists a note's history, newest first.
func (s *Store) Versions(ctx context.Context, student, noteID string) ([]Version, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+versionColumns+" FROM versions v WHERE v.student_id = ? AND v.note_id = ? ORDER BY v.number DESC", student, noteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Version{}
	for rows.Next() {
		var v Version
		if err := rows.Scan(v.targets()...); err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errNotFound
	}
	return list, nil
}

// VersionFiles finds a version by its ID, which always means the same content.
func (s *Store) VersionFiles(ctx context.Context, student, noteID, id string) ([]FileRef, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT f.name, f.hash FROM version_files f WHERE f.student_id = ?1 AND f.note_id = ?2 AND f.number =
		(SELECT MAX(number) FROM versions WHERE student_id = ?1 AND note_id = ?2 AND hash = ?3) ORDER BY f.name`, student, noteID, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []FileRef{}
	for rows.Next() {
		var f FileRef
		if err := rows.Scan(&f.Name, &f.Hash); err != nil {
			return nil, err
		}
		list = append(list, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errNotFound // Unknown, or a deletion, which has no files.
	}
	return list, nil
}

// ForgetHistory deletes all versions except the current one for good. For a deleted note, that is all its content.
func (s *Store) ForgetHistory(ctx context.Context, student, noteID string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var current int64
		if err := tx.QueryRow("SELECT current FROM notes WHERE student_id = ? AND id = ?", student, noteID).Scan(&current); errors.Is(err, sql.ErrNoRows) {
			return errNotFound
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM versions WHERE student_id = ? AND note_id = ? AND number <> ?", student, noteID, current); err != nil {
			return err
		}
		return markIdle(tx, s.now())
	})
}

// CurrentBytes is the part of the used space that current versions need. The rest is history, trash and uploads.
func (s *Store) CurrentBytes(ctx context.Context, student string) (size int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM files WHERE student_id = ?1 AND hash IN (
		SELECT f.hash FROM version_files f JOIN notes n ON n.student_id = f.student_id AND n.id = f.note_id AND n.current = f.number WHERE f.student_id = ?1)`,
		student).Scan(&size)
	return
}

/* ---------- Cleanup ---------- */

type storedFile struct{ student, hash string }

// UnusedFiles lists files that may be deleted from disk.
func (s *Store) UnusedFiles(ctx context.Context) ([]storedFile, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT student_id, hash FROM files WHERE idle_since <> 0 AND idle_since < CASE was_used WHEN 1 THEN ? ELSE ? END",
		s.now().Add(-unusedFileLife).Unix(), s.now().Add(-unsentFileLife).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []storedFile
	for rows.Next() {
		var f storedFile
		if err := rows.Scan(&f.student, &f.hash); err != nil {
			return nil, err
		}
		list = append(list, f)
	}
	return list, rows.Err()
}

func (s *Store) ForgetFile(ctx context.Context, f storedFile) error {
	return changed(s.db.ExecContext(ctx, "DELETE FROM files WHERE student_id = ? AND hash = ? AND idle_since <> 0", f.student, f.hash))
}

// FoldersToErase lists deleted accounts whose files are due.
func (s *Store) FoldersToErase(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT student_id FROM erase_folders WHERE erase_at <= ? AND student_id NOT IN (SELECT id FROM students)", s.now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		list = append(list, id)
	}
	return list, rows.Err()
}

func (s *Store) FolderErased(ctx context.Context, student string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM erase_folders WHERE student_id = ?", student)
	return err
}
