package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	codeLife        = 7 * 24 * time.Hour
	deviceIdleLife  = 90 * 24 * time.Hour
	adminIdleLife   = 30 * time.Minute
	closingTime     = 60 * 24 * time.Hour
	maxDeviceLength = 60
)

var (
	errNotFound   = errors.New("not found")
	errTaken      = errors.New("this username is already on the list")
	errBadCode    = errors.New("this code is wrong, used or expired")
	usernameRules = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
)

// schema steps run in order, each once. Never edit a released step: add a new one.
var schema = []string{`
CREATE TABLE students (
	id            TEXT PRIMARY KEY,
	username      TEXT NOT NULL UNIQUE,
	name          TEXT NOT NULL,
	class         TEXT NOT NULL DEFAULT '',
	limit_bytes   INTEGER NOT NULL,
	password_hash TEXT NOT NULL DEFAULT '', -- empty until the student used a code
	closes_at     INTEGER NOT NULL DEFAULT 0, -- 0 while the account is not closing
	created_at    INTEGER NOT NULL
) STRICT;
CREATE TABLE codes ( -- at most one unused code per student
	student_id TEXT PRIMARY KEY REFERENCES students(id) ON DELETE CASCADE,
	hash       TEXT NOT NULL UNIQUE,
	expires_at INTEGER NOT NULL
) STRICT;
CREATE TABLE devices (
	id         TEXT PRIMARY KEY,
	student_id TEXT NOT NULL REFERENCES students(id) ON DELETE CASCADE,
	token_hash TEXT NOT NULL UNIQUE,
	name       TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	used_at    INTEGER NOT NULL
) STRICT;
CREATE INDEX devices_by_student ON devices(student_id);
CREATE TABLE admin_sessions (
	token_hash TEXT PRIMARY KEY,
	used_at    INTEGER NOT NULL
) STRICT;
CREATE TABLE settings (
	name  TEXT PRIMARY KEY,
	value TEXT NOT NULL
) STRICT;
`, `
CREATE TABLE notes (
	student_id TEXT NOT NULL REFERENCES students(id) ON DELETE CASCADE,
	id         TEXT NOT NULL,
	current    INTEGER NOT NULL, -- the number of the current version
	PRIMARY KEY (student_id, id)
) STRICT;
CREATE TABLE versions (
	student_id  TEXT NOT NULL,
	note_id     TEXT NOT NULL,
	number      INTEGER NOT NULL, -- for order and display only: after a restored backup, numbers can repeat
	hash        TEXT NOT NULL,    -- identifies the content, see versionID
	kind        TEXT NOT NULL CHECK (kind IN ('normal', 'conflict', 'deleted')),
	base        TEXT NOT NULL,    -- the version this one was made from
	device_id   TEXT NOT NULL,
	device_name TEXT NOT NULL,
	edited_at   INTEGER NOT NULL,
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (student_id, note_id, number),
	FOREIGN KEY (student_id, note_id) REFERENCES notes(student_id, id) ON DELETE CASCADE
) STRICT;
CREATE TABLE version_files (
	student_id TEXT NOT NULL,
	note_id    TEXT NOT NULL,
	number     INTEGER NOT NULL,
	name       TEXT NOT NULL,
	hash       TEXT NOT NULL,
	PRIMARY KEY (student_id, note_id, number, name),
	FOREIGN KEY (student_id, note_id, number) REFERENCES versions(student_id, note_id, number) ON DELETE CASCADE
) STRICT;
CREATE INDEX version_files_by_hash ON version_files(student_id, hash);
CREATE TABLE files (
	student_id TEXT NOT NULL REFERENCES students(id) ON DELETE CASCADE,
	hash       TEXT NOT NULL,
	size       INTEGER NOT NULL,           -- on disk, compressed
	was_used   INTEGER NOT NULL DEFAULT 0, -- 1 once a version contained it
	idle_since INTEGER NOT NULL,           -- 0 while a version contains it
	PRIMARY KEY (student_id, hash)
) STRICT;
CREATE TABLE erase_folders ( -- files of deleted accounts
	student_id TEXT PRIMARY KEY,
	erase_at   INTEGER NOT NULL
) STRICT;
`}

// Store is the server's database: students, codes, devices and the admin login.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

func openStore(folder string) (*Store, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(filepath.Join(folder, "notetake.db"))
	if err != nil {
		return nil, err
	}
	// Commands and the running server may use the file at the same time, so writers wait for each other.
	options := url.Values{
		"_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "foreign_keys(1)", "synchronous(FULL)"},
		"_txlock": {"immediate"},
	}
	db, err := sql.Open("sqlite", path+"?"+options.Encode())
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, now: time.Now}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("could not open the database: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	return s.write(context.Background(), func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > len(schema) {
			return errors.New("it was made by a newer version of the NoteTake server")
		}
		for i := version; i < len(schema); i++ {
			if _, err := tx.Exec(schema[i]); err != nil {
				return err
			}
		}
		_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", len(schema)))
		return err
	})
}

// write runs f in one transaction: either everything in it happens, or nothing.
func (s *Store) write(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// changed turns "no row matched" into errNotFound.
func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return errNotFound
}

/* ---------- Students ---------- */

type Student struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	Name       string `json:"name"`
	Class      string `json:"class"`
	LimitBytes int64  `json:"limitBytes"`
	Joined     bool   `json:"joined"`    // Has picked a password.
	CodeUntil  int64  `json:"codeUntil"` // Unix seconds, 0 without a usable code.
	ClosesAt   int64  `json:"closesAt"`  // Unix seconds, 0 while not closing.
	Devices    int    `json:"devices"`   // Signed-in devices.
	UsedBytes  int64  `json:"usedBytes"` // Counts towards the limit, old versions included.
}

// NewStudent is one line of the student list. LimitBytes 0 means "not given".
type NewStudent struct {
	Username, Name, Class string
	LimitBytes            int64
}

func (n *NewStudent) clean() error {
	n.Username = strings.ToLower(strings.TrimSpace(n.Username))
	n.Name = strings.TrimSpace(n.Name)
	n.Class = strings.TrimSpace(n.Class)
	switch {
	case !usernameRules.MatchString(n.Username):
		return bad("username", n.Username, "usernames have 2 to 64 letters a-z, digits, dots, dashes or underscores")
	case n.Name == "" || utf8.RuneCountInString(n.Name) > 100:
		return bad("name", n.Username, "names have 1 to 100 characters")
	case utf8.RuneCountInString(n.Class) > 40:
		return bad("class", n.Username, "classes have at most 40 characters")
	case n.LimitBytes < 0:
		return bad("limit", n.Username, "the storage limit must be more than 0")
	}
	return nil
}

const studentColumns = `s.id, s.username, s.name, s.class, s.limit_bytes, s.password_hash <> '', s.closes_at,
	COALESCE((SELECT expires_at FROM codes c WHERE c.student_id = s.id AND c.expires_at > ?1), 0),
	(SELECT COUNT(*) FROM devices d WHERE d.student_id = s.id AND d.used_at > ?2),
	(SELECT COALESCE(SUM(f.size), 0) FROM files f WHERE f.student_id = s.id AND (f.idle_since = 0 OR f.was_used = 0))`

func (s *Store) studentArgs(more ...any) []any {
	return append([]any{s.now().Unix(), s.now().Add(-deviceIdleLife).Unix()}, more...)
}

func scanStudent(row interface{ Scan(...any) error }) (Student, error) {
	var st Student
	err := row.Scan(&st.ID, &st.Username, &st.Name, &st.Class, &st.LimitBytes, &st.Joined, &st.ClosesAt, &st.CodeUntil, &st.Devices, &st.UsedBytes)
	if errors.Is(err, sql.ErrNoRows) {
		err = errNotFound
	}
	return st, err
}

func (s *Store) Students(ctx context.Context) ([]Student, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+studentColumns+" FROM students s ORDER BY s.class, s.name, s.username", s.studentArgs()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Student{}
	for rows.Next() {
		st, err := scanStudent(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, st)
	}
	return list, rows.Err()
}

func (s *Store) Student(ctx context.Context, id string) (Student, error) {
	return scanStudent(s.db.QueryRowContext(ctx, "SELECT "+studentColumns+" FROM students s WHERE s.id = ?3", s.studentArgs(id)...))
}

func (s *Store) StudentByUsername(ctx context.Context, username string) (Student, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	return scanStudent(s.db.QueryRowContext(ctx, "SELECT "+studentColumns+" FROM students s WHERE s.username = ?3", s.studentArgs(username)...))
}

// Code is shown once, when it is made. The database only keeps its hash.
type Code struct {
	Username  string `json:"username"`
	Name      string `json:"name"`
	Class     string `json:"class"`
	Code      string `json:"code"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (s *Store) newCode(tx *sql.Tx, studentID string, n NewStudent) (Code, error) {
	code, expires := randomCode(), s.now().Add(codeLife).Unix()
	_, err := tx.Exec(`INSERT INTO codes (student_id, hash, expires_at) VALUES (?, ?, ?)
		ON CONFLICT (student_id) DO UPDATE SET hash = excluded.hash, expires_at = excluded.expires_at`,
		studentID, hashSecret(cleanCode(code)), expires)
	return Code{n.Username, n.Name, n.Class, code, expires}, err
}

func (s *Store) insertStudent(tx *sql.Tx, n NewStudent) (Code, error) {
	id := randomID()
	_, err := tx.Exec("INSERT INTO students (id, username, name, class, limit_bytes, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		id, n.Username, n.Name, n.Class, n.LimitBytes, s.now().Unix())
	if err != nil {
		return Code{}, err
	}
	return s.newCode(tx, id, n)
}

func (s *Store) AddStudent(ctx context.Context, n NewStudent, defaultLimit int64) (Code, error) {
	if err := n.clean(); err != nil {
		return Code{}, err
	}
	if n.LimitBytes == 0 {
		n.LimitBytes = defaultLimit
	}
	var code Code
	err := s.write(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM students WHERE username = ?)", n.Username).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return errTaken
		}
		var err error
		code, err = s.insertStudent(tx, n)
		return err
	})
	return code, err
}

type ImportResult struct {
	Codes   []Code `json:"codes"`   // One for each new student.
	Updated int    `json:"updated"` // Students already on the list whose name, class or limit was refreshed.
	// Names of students in the file whose accounts are closing. An old file could list someone who was removed on
	// purpose, so the admin decides whether to put them back.
	Closing []string `json:"closing"`
}

// Import adds a whole list, or nothing if one line is wrong. Students already on the list keep their account.
// Nobody is removed: a list with a missing line must never close an account.
func (s *Store) Import(ctx context.Context, list []NewStudent, defaultLimit int64) (ImportResult, error) {
	result := ImportResult{Codes: []Code{}, Closing: []string{}}
	seen := map[string]bool{}
	for i := range list {
		if err := list[i].clean(); err != nil {
			return result, err
		}
		if seen[list[i].Username] {
			return result, bad("twice", list[i].Username, "this student is in the file twice")
		}
		seen[list[i].Username] = true
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		for _, n := range list {
			var closes int64
			err := tx.QueryRow("UPDATE students SET name = ?1, class = CASE WHEN ?2 <> '' THEN ?2 ELSE class END, limit_bytes = CASE WHEN ?3 > 0 THEN ?3 ELSE limit_bytes END WHERE username = ?4 RETURNING closes_at",
				n.Name, n.Class, n.LimitBytes, n.Username).Scan(&closes)
			if err == nil && closes != 0 {
				result.Closing = append(result.Closing, n.Name)
				continue
			}
			if err == nil {
				result.Updated++
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if n.LimitBytes == 0 {
				n.LimitBytes = defaultLimit
			}
			code, err := s.insertStudent(tx, n)
			if err != nil {
				return err
			}
			result.Codes = append(result.Codes, code)
		}
		return nil
	})
	if err != nil {
		return ImportResult{Codes: []Code{}, Closing: []string{}}, err
	}
	return result, nil
}

// NewCode replaces the student's unused code. For a student who already joined, it is a
// password reset code. Closing accounts get one too, so the student can still fetch the notes.
func (s *Store) NewCode(ctx context.Context, id string) (Code, error) {
	var code Code
	err := s.write(ctx, func(tx *sql.Tx) error {
		var n NewStudent
		err := tx.QueryRow("SELECT username, name, class FROM students WHERE id = ?", id).Scan(&n.Username, &n.Name, &n.Class)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		code, err = s.newCode(tx, id, n)
		return err
	})
	return code, err
}

func (s *Store) SetLimit(ctx context.Context, id string, bytes int64) error {
	if bytes <= 0 {
		return bad("limit", "", "the storage limit must be more than 0")
	}
	return changed(s.db.ExecContext(ctx, "UPDATE students SET limit_bytes = ? WHERE id = ?", bytes, id))
}

// CloseStudent takes a student off the list. An account that was never used is removed at once. Others get time
// to download their notes.
func (s *Store) CloseStudent(ctx context.Context, id string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		err := changed(tx.Exec("DELETE FROM students WHERE id = ? AND password_hash = ''", id))
		if !errors.Is(err, errNotFound) {
			return err
		}
		if _, err := tx.Exec("DELETE FROM codes WHERE student_id = ?", id); err != nil {
			return err
		}
		return changed(tx.Exec("UPDATE students SET closes_at = CASE WHEN closes_at = 0 THEN ? ELSE closes_at END WHERE id = ?",
			s.now().Add(closingTime).Unix(), id))
	})
}

func (s *Store) ReopenStudent(ctx context.Context, id string) error {
	return changed(s.db.ExecContext(ctx, "UPDATE students SET closes_at = 0 WHERE id = ?", id))
}

func (s *Store) SignOutAll(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM devices WHERE student_id = ?", id)
	return err
}

// Cleanup removes what has run out: closed accounts, codes, devices and admin logins.
func (s *Store) Cleanup(ctx context.Context) error {
	now := s.now()
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT OR IGNORE INTO erase_folders SELECT id, ? FROM students WHERE closes_at <> 0 AND closes_at <= ?",
			now.Add(unusedFileLife).Unix(), now.Unix()); err != nil {
			return err
		}
		for _, q := range []struct {
			query string
			limit time.Time
		}{
			{"DELETE FROM students WHERE closes_at <> 0 AND closes_at <= ?", now},
			{"DELETE FROM codes WHERE expires_at <= ?", now},
			{"DELETE FROM devices WHERE used_at <= ?", now.Add(-deviceIdleLife)},
			{"DELETE FROM admin_sessions WHERE used_at <= ?", now.Add(-adminIdleLife)},
		} {
			if _, err := tx.Exec(q.query, q.limit.Unix()); err != nil {
				return err
			}
		}
		return thinHistory(tx, now)
	})
}

/* ---------- Student logins ---------- */

// CodeWorks is a cheap check before the slow password hashing.
func (s *Store) CodeWorks(ctx context.Context, code string) error {
	var ok bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM codes WHERE hash = ? AND expires_at > ?)",
		hashSecret(cleanCode(code)), s.now().Unix()).Scan(&ok)
	if err == nil && !ok {
		err = errBadCode
	}
	return err
}

// UseCode sets the password of the code's student and signs in this device. Every other device is signed out.
func (s *Store) UseCode(ctx context.Context, code, passwordHash, device string) (studentID, token string, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRow("DELETE FROM codes WHERE hash = ? AND expires_at > ? RETURNING student_id",
			hashSecret(cleanCode(code)), s.now().Unix()).Scan(&studentID)
		if errors.Is(err, sql.ErrNoRows) {
			return errBadCode
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE students SET password_hash = ? WHERE id = ?", passwordHash, studentID); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM devices WHERE student_id = ?", studentID); err != nil {
			return err
		}
		token, err = s.addDevice(tx, studentID, device)
		return err
	})
	return
}

// PasswordHash returns the student's ID and password hash. The hash is empty if there is nothing to log in to.
func (s *Store) PasswordHash(ctx context.Context, username string) (id, hash string, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT id, password_hash FROM students WHERE username = ?",
		strings.ToLower(strings.TrimSpace(username))).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

// AddDevice signs in a device after its password was checked. It fails if the password changed since the check.
func (s *Store) AddDevice(ctx context.Context, studentID, checkedHash, device string) (token string, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		var same bool
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM students WHERE id = ? AND password_hash = ?)", studentID, checkedHash).Scan(&same); err != nil {
			return err
		}
		if !same {
			return errNotFound
		}
		token, err = s.addDevice(tx, studentID, device)
		return err
	})
	return
}

func (s *Store) addDevice(tx *sql.Tx, studentID, name string) (string, error) {
	token, now := randomToken(), s.now().Unix()
	_, err := tx.Exec("INSERT INTO devices (id, student_id, token_hash, name, created_at, used_at) VALUES (?, ?, ?, ?, ?, ?)",
		randomID(), studentID, hashSecret(token), cleanDevice(name), now, now)
	return token, err
}

func cleanDevice(name string) string {
	name = strings.Join(strings.Fields(strings.ToValidUTF8(name, "")), " ")
	if r := []rune(name); len(r) > maxDeviceLength {
		name = string(r[:maxDeviceLength])
	}
	if name == "" {
		return "Unnamed device"
	}
	return name
}

// ChangePassword replaces the password if it is still the one that was checked, and signs out all other devices.
func (s *Store) ChangePassword(ctx context.Context, studentID, checkedHash, newHash, keepDevice string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.Exec("UPDATE students SET password_hash = ? WHERE id = ? AND password_hash = ?", newHash, studentID, checkedHash)); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM codes WHERE student_id = ?", studentID); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM devices WHERE student_id = ? AND id <> ?", studentID, keepDevice)
		return err
	})
}

type Device struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt int64  `json:"createdAt"`
	UsedAt    int64  `json:"usedAt"`
	Current   bool   `json:"current"`
}

// DeviceByToken finds who is asking. Being used keeps a device signed in.
func (s *Store) DeviceByToken(ctx context.Context, token string) (deviceID, studentID string, err error) {
	var used int64
	now := s.now()
	err = s.db.QueryRowContext(ctx, "SELECT id, student_id, used_at FROM devices WHERE token_hash = ? AND used_at > ?",
		hashSecret(token), now.Add(-deviceIdleLife).Unix()).Scan(&deviceID, &studentID, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errNotFound
	}
	if err == nil && now.Unix()-used > 3600 { // Once an hour is exact enough.
		_, err = s.db.ExecContext(ctx, "UPDATE devices SET used_at = ? WHERE id = ?", now.Unix(), deviceID)
	}
	return
}

func (s *Store) Devices(ctx context.Context, studentID, current string) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, name, created_at, used_at FROM devices WHERE student_id = ? AND used_at > ? ORDER BY used_at DESC, id",
		studentID, s.now().Add(-deviceIdleLife).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Device{}
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.Name, &d.CreatedAt, &d.UsedAt); err != nil {
			return nil, err
		}
		d.Current = d.ID == current
		list = append(list, d)
	}
	return list, rows.Err()
}

func (s *Store) RemoveDevice(ctx context.Context, studentID, deviceID string) error {
	return changed(s.db.ExecContext(ctx, "DELETE FROM devices WHERE id = ? AND student_id = ?", deviceID, studentID))
}

/* ---------- The admin login ---------- */

const (
	adminPassword = "admin_password"
	adminSetup    = "admin_setup_code"
)

func (s *Store) setting(ctx context.Context, name string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE name = ?", name).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return value, err
}

func (s *Store) putSetting(ctx context.Context, name, value string) error {
	return s.write(ctx, func(tx *sql.Tx) error { return putSetting(tx, name, value) })
}

func putSetting(tx *sql.Tx, name, value string) error {
	_, err := tx.Exec("INSERT INTO settings (name, value) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET value = excluded.value", name, value)
	return err
}

func (s *Store) AdminPasswordHash(ctx context.Context) (string, error) {
	return s.setting(ctx, adminPassword)
}

// NewSetupCode makes the code that lets someone set the admin password. With reset, the old password stops working.
// Without it, nothing happens if a password is already set, and the code is empty.
func (s *Store) NewSetupCode(ctx context.Context, reset bool) (string, error) {
	code := randomCode()
	err := s.write(ctx, func(tx *sql.Tx) error {
		if reset {
			if _, err := tx.Exec("DELETE FROM settings WHERE name = ?", adminPassword); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM admin_sessions"); err != nil {
				return err
			}
		}
		var isSet bool
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM settings WHERE name = ?)", adminPassword).Scan(&isSet); err != nil {
			return err
		}
		if isSet {
			code = ""
			return nil
		}
		return putSetting(tx, adminSetup, hashSecret(cleanCode(code)))
	})
	return code, err
}

func (s *Store) SetupCodeWorks(ctx context.Context, code string) error {
	hash, err := s.setting(ctx, adminSetup)
	if err == nil && (hash == "" || hash != hashSecret(cleanCode(code))) {
		err = errBadCode
	}
	return err
}

// UseSetupCode sets the admin password and signs the admin in.
func (s *Store) UseSetupCode(ctx context.Context, code, passwordHash string) (token string, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.Exec("DELETE FROM settings WHERE name = ? AND value = ?", adminSetup, hashSecret(cleanCode(code)))); err != nil {
			if errors.Is(err, errNotFound) {
				return errBadCode
			}
			return err
		}
		if err := putSetting(tx, adminPassword, passwordHash); err != nil {
			return err
		}
		token, err = s.addAdminSession(tx)
		return err
	})
	return
}

func (s *Store) AddAdminSession(ctx context.Context, checkedHash string) (token string, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		var same bool
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM settings WHERE name = ? AND value = ?)", adminPassword, checkedHash).Scan(&same); err != nil {
			return err
		}
		if !same {
			return errNotFound
		}
		token, err = s.addAdminSession(tx)
		return err
	})
	return
}

func (s *Store) addAdminSession(tx *sql.Tx) (string, error) {
	token := randomToken()
	_, err := tx.Exec("INSERT INTO admin_sessions (token_hash, used_at) VALUES (?, ?)", hashSecret(token), s.now().Unix())
	return token, err
}

// UseAdminSession checks an admin login and keeps it alive.
func (s *Store) UseAdminSession(ctx context.Context, token string) error {
	return changed(s.db.ExecContext(ctx, "UPDATE admin_sessions SET used_at = ? WHERE token_hash = ? AND used_at > ?",
		s.now().Unix(), hashSecret(token), s.now().Add(-adminIdleLife).Unix()))
}

func (s *Store) EndAdminSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM admin_sessions WHERE token_hash = ?", hashSecret(token))
	return err
}
