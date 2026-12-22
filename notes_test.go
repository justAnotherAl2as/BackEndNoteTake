package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	note1 = "11111111-1111-4111-8111-111111111111"
	note2 = "22222222-2222-4222-8222-222222222222"
)

func hashOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func files(contents ...string) []FileRef {
	list := []FileRef{}
	for i, c := range contents {
		list = append(list, FileRef{fmt.Sprintf("pages/%d.json", i), hashOf(c)})
	}
	return list
}

func (w *world) upload(token string, contents ...string) {
	w.Helper()
	for _, c := range contents {
		w.want(204, w.api, "PUT", "/api/files/"+hashOf(c), token, []byte(c))
	}
}

// save uploads and saves. It returns the new version's ID.
func (w *world) save(token, note, base string, contents ...string) string {
	w.Helper()
	w.upload(token, contents...)
	return w.want(200, w.api, "PUT", "/api/notes/"+note, token, map[string]any{"base": base, "files": files(contents...)})["id"].(string)
}

func (w *world) student(name string) string {
	w.Helper()
	return w.join(w.add(name).Code, goodPassword)
}

func (w *world) secondDevice(name string) string {
	w.Helper()
	return w.want(200, w.api, "POST", "/api/login", "", login(name, goodPassword))["token"].(string)
}

func (w *world) list(token, path string) (list []map[string]any) {
	w.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	w.api.ServeHTTP(recorder, r)
	if recorder.Code != 200 || json.Unmarshal(recorder.Body.Bytes(), &list) != nil {
		w.Fatalf("GET %s: %d %s", path, recorder.Code, recorder.Body)
	}
	return
}

func (w *world) read(token, hash string) string {
	w.Helper()
	r := httptest.NewRequest("GET", "/api/files/"+hash, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	w.api.ServeHTTP(recorder, r)
	if recorder.Code != 200 {
		w.Fatalf("got %d", recorder.Code)
	}
	return recorder.Body.String()
}

func (w *world) cleanup() {
	w.Helper()
	if err := w.store.Cleanup(context.Background()); err != nil {
		w.Fatal(err)
	}
	if err := w.files.clean(context.Background(), w.store); err != nil {
		w.Fatal(err)
	}
}

func TestSaveAndGetBackOnAFreshInstall(t *testing.T) {
	w := newWorld(t)
	laptop := w.student("anna")
	w.want(409, w.api, "PUT", "/api/notes/"+note1, laptop, map[string]any{"files": files("one", "two")}) // Not uploaded yet.
	id := w.save(laptop, note1, "", "one", "two")
	if id != versionID(files("one", "two")) {
		t.Fatal(id)
	}
	fresh := w.secondDevice("anna")
	notes := w.list(fresh, "/api/notes")
	if len(notes) != 1 || notes[0]["id"] != id || notes[0]["noteId"] != note1 {
		t.Fatal(notes)
	}
	got := w.list(fresh, "/api/notes/"+note1+"/versions/"+id)
	if len(got) != 2 || w.read(fresh, got[0]["hash"].(string)) != "one" || w.read(fresh, got[1]["hash"].(string)) != "two" {
		t.Fatal(got)
	}
}

func TestNothingNewIsCheapToAsk(t *testing.T) {
	w := newWorld(t)
	token := w.student("anna")
	id := w.save(token, note1, "", "one")
	ask := func(tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/notes", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-None-Match", tag)
		recorder := httptest.NewRecorder()
		w.api.ServeHTTP(recorder, r)
		return recorder
	}
	tag := ask("").Header().Get("ETag")
	if again := ask(tag); again.Code != 304 || again.Body.Len() != 0 {
		t.Fatal(again.Code)
	}
	w.save(token, note1, id, "two")
	if ask(tag).Code != 200 {
		t.Fatal("a change was missed")
	}
}

func TestConflictKeepsBothCopies(t *testing.T) {
	w := newWorld(t)
	laptop := w.student("anna")
	pc := w.secondDevice("anna")
	base := w.save(laptop, note1, "", "start")
	onPC := w.save(pc, note1, base, "from the PC")
	w.upload(laptop, "from the laptop")
	body := map[string]any{"base": base, "files": files("from the laptop")}
	refused := w.want(409, w.api, "PUT", "/api/notes/"+note1, laptop, body)
	if refused["error"] != "changed" || refused["current"].(map[string]any)["id"] != onPC {
		t.Fatal(refused)
	}
	// The copy is safe before the student answers, and nothing changes for the PC.
	body["historyOnly"] = true
	mine := w.want(200, w.api, "PUT", "/api/notes/"+note1, laptop, body)["id"].(string)
	if notes := w.list(pc, "/api/notes"); notes[0]["id"] != onPC {
		t.Fatal(notes)
	}
	// Writing goes on: only the latest copy of this conflict stays.
	w.upload(laptop, "from the laptop, longer")
	w.want(200, w.api, "PUT", "/api/notes/"+note1, laptop, map[string]any{"base": base, "files": files("from the laptop, longer"), "historyOnly": true})
	if v := w.list(pc, "/api/notes/"+note1+"/versions"); len(v) != 3 {
		t.Fatal(v)
	}
	w.want(404, w.api, "GET", "/api/notes/"+note1+"/versions/"+mine, pc, nil)
	// The student picks the laptop's copy. The PC's copy stays in the history.
	w.want(200, w.api, "PUT", "/api/notes/"+note1, laptop, map[string]any{"base": onPC, "files": files("from the laptop, longer"), "keepOld": true})
	if got := w.list(pc, "/api/notes/"+note1+"/versions/"+onPC); w.read(pc, got[0]["hash"].(string)) != "from the PC" {
		t.Fatal(got)
	}
}

func TestRepeatingALostRequestIsSafe(t *testing.T) {
	w := newWorld(t)
	token := w.student("anna")
	base := w.save(token, note1, "", "one")
	first := w.save(token, note1, base, "two")
	if again := w.save(token, note1, base, "two"); again != first {
		t.Fatal("got a new version")
	}
	if v := w.list(token, "/api/notes/"+note1+"/versions"); len(v) != 2 {
		t.Fatal(v)
	}
}

func TestDeleteAndBringBack(t *testing.T) {
	w := newWorld(t)
	token := w.student("anna")
	id := w.save(token, note1, "", "one")
	w.want(409, w.api, "DELETE", "/api/notes/"+note1+"?base="+versionID(files("other")), token, nil)
	gone := w.want(200, w.api, "DELETE", "/api/notes/"+note1+"?base="+id, token, nil)
	if gone["kind"] != "deleted" {
		t.Fatal(gone)
	}
	// An old device can't bring it back by accident.
	w.upload(token, "old edit")
	refused := w.want(409, w.api, "PUT", "/api/notes/"+note1, token, map[string]any{"base": id, "files": files("old edit")})
	if refused["current"].(map[string]any)["kind"] != "deleted" {
		t.Fatal(refused)
	}
	w.clock = w.clock.Add(29 * 24 * time.Hour)
	w.cleanup()
	back := w.save(token, note1, gone["id"].(string), "one")
	if back != id {
		t.Fatal(back)
	}
	// Deleted again, and this time for longer than 30 days.
	w.want(200, w.api, "DELETE", "/api/notes/"+note1+"?base="+back, token, nil)
	w.clock = w.clock.Add(31 * 24 * time.Hour)
	w.want(200, w.api, "GET", "/api/account", token, nil)
	w.cleanup()
	w.want(404, w.api, "GET", "/api/notes/"+note1+"/versions/"+id, token, nil)
	if notes := w.list(token, "/api/notes"); len(notes) != 1 || notes[0]["kind"] != "deleted" {
		t.Fatal("the server forgot that the note was deleted")
	}
}

func TestHistoryThinning(t *testing.T) {
	w := newWorld(t)
	laptop := w.student("anna")
	pc := w.secondDevice("anna")
	id := w.save(laptop, note1, "", "0")
	for i := 1; i <= 30; i++ { // An hour of writing, one version every 2 minutes.
		w.clock = w.clock.Add(2 * time.Minute)
		id = w.save(laptop, note1, id, fmt.Sprint(i))
	}
	if n := len(w.list(laptop, "/api/notes/"+note1+"/versions")); n != 7 {
		t.Fatalf("%d versions for one hour", n)
	}
	// The other device's version is never treated as a draft.
	fromPC := w.save(pc, note1, id, "pc")
	last := w.save(laptop, note1, fromPC, "laptop again")
	w.list(laptop, "/api/notes/"+note1+"/versions/"+fromPC)
	// A version replaced on purpose isn't either.
	w.want(200, w.api, "PUT", "/api/notes/"+note1, laptop, map[string]any{"base": last, "files": files("0"), "keepOld": true})
	w.list(laptop, "/api/notes/"+note1+"/versions/"+last)

	w.clock = w.clock.Add(31 * 24 * time.Hour)
	w.cleanup()
	if n := len(w.list(laptop, "/api/notes/"+note1+"/versions")); n < 2 || n > 3 { // One hour can touch two weeks.
		t.Fatalf("%d versions after a month", n)
	}
	w.clock = w.clock.Add(60 * 24 * time.Hour)
	w.list(laptop, "/api/notes")
	w.clock = w.clock.Add(80 * 24 * time.Hour)
	w.list(laptop, "/api/notes")
	w.clock = w.clock.Add(80 * 24 * time.Hour)
	w.list(laptop, "/api/notes")
	w.clock = w.clock.Add(80 * 24 * time.Hour)
	w.list(laptop, "/api/notes")
	w.clock = w.clock.Add(80 * 24 * time.Hour)
	w.cleanup()
	v := w.list(laptop, "/api/notes/"+note1+"/versions")
	if len(v) != 1 || w.read(laptop, hashOf("0")) != "0" {
		t.Fatal("after a year, only the current version should be left", v)
	}
}

func TestLimit(t *testing.T) {
	w := newWorld(t)
	token := w.student("anna")
	ctx := context.Background()
	anna, _ := w.store.StudentByUsername(ctx, "anna")
	noise := func(seed int64) string {
		b := make([]byte, 400_000)
		rand.New(rand.NewSource(seed)).Read(b)
		return string(b)
	}
	w.store.SetLimit(ctx, anna.ID, 1_000_000)
	first := w.save(token, note1, "", noise(1))
	second := w.save(token, note1, first, noise(2)) // The first is still in the history.
	w.want(507, w.api, "PUT", "/api/files/"+hashOf(noise(3)), token, []byte(noise(3)))
	account := w.want(200, w.api, "GET", "/api/account", token, nil)
	if used, old := account["usedBytes"].(float64), account["oldBytes"].(float64); used < 800_000 || old < 400_000 || old > 401_000 {
		t.Fatal(used, old)
	}
	// The student clears the history, and there is room again.
	w.want(204, w.api, "DELETE", "/api/notes/"+note1+"/versions", token, nil)
	third := w.save(token, note1, second, noise(3))
	// Deleting works when the account is full, and emptying the trash frees everything.
	w.store.SetLimit(ctx, anna.ID, 1<<20)
	w.want(200, w.api, "DELETE", "/api/notes/"+note1+"?base="+third, token, nil)
	w.want(204, w.api, "DELETE", "/api/notes/"+note1+"/versions", token, nil)
	if used := w.want(200, w.api, "GET", "/api/account", token, nil)["usedBytes"].(float64); used != 0 {
		t.Fatal(used)
	}
	// But nobody can fill the disk by clearing over and over: files stay for 15 days.
	last := noise(4) + noise(5) + noise(6)[:150_000]
	w.want(507, w.api, "PUT", "/api/files/"+hashOf(last), token, []byte(last))
}

func TestStudentsAreSeparate(t *testing.T) {
	w := newWorld(t)
	anna, bert := w.student("anna"), w.student("bert")
	id := w.save(anna, note1, "", "secret")
	w.want(404, w.api, "GET", "/api/files/"+hashOf("secret"), bert, nil)
	w.want(404, w.api, "GET", "/api/notes/"+note1+"/versions", bert, nil)
	w.want(404, w.api, "GET", "/api/notes/"+note1+"/versions/"+id, bert, nil)
	w.want(404, w.api, "DELETE", "/api/notes/"+note1+"/versions", bert, nil)
	w.want(409, w.api, "DELETE", "/api/notes/"+note1+"?base="+id, bert, nil)
	missing := w.want(200, w.api, "POST", "/api/files/missing", bert, map[string]any{"hashes": []string{hashOf("secret")}})
	if len(missing["missing"].([]any)) != 1 {
		t.Fatal("Bert can find out what Anna has")
	}
	w.want(409, w.api, "PUT", "/api/notes/"+note2, bert, map[string]any{"files": files("secret")})
	w.save(bert, note1, "", "bert's own") // The same note ID is no problem.
	if w.read(anna, hashOf("secret")) != "secret" {
		t.Fatal()
	}
	w.want(401, w.api, "GET", "/api/notes", "", nil)
}

func TestBadUploads(t *testing.T) {
	w := newWorld(t)
	token := w.student("anna")
	w.want(400, w.api, "PUT", "/api/files/"+hashOf("a"), token, []byte("b"))
	w.want(400, w.api, "PUT", "/api/files/..%2f..%2fnotetake.db", token, []byte("b"))
	w.upload(token, "a")
	for _, name := range []string{"../a", "/a", "a/../b", "a/b/c", `a\b`, "C:a", "a.", ".a", "", "a\x00", strings.Repeat("a", 101)} {
		w.want(400, w.api, "PUT", "/api/notes/"+note1, token, map[string]any{"files": []FileRef{{name, hashOf("a")}}})
	}
	w.want(400, w.api, "PUT", "/api/notes/"+note1, token, map[string]any{"files": []FileRef{{"a", hashOf("a")}, {"A", hashOf("a")}}})
	w.want(400, w.api, "PUT", "/api/notes/"+note1, token, map[string]any{"files": []FileRef{}})
	w.want(400, w.api, "PUT", "/api/notes/not-an-id", token, map[string]any{"files": files("a")})
	big, _ := pack(bytes.Repeat([]byte{0}, maxFileBytes+1), hashOf(string(bytes.Repeat([]byte{0}, maxFileBytes+1))))
	if _, err := unpack(big); err == nil {
		t.Fatal("a zip bomb was unpacked")
	}
}

func TestStorageGone(t *testing.T) {
	w := newWorld(t)
	token := w.student("anna")
	id := w.save(token, note1, "", "one")
	marker := filepath.Join(w.files.folder, markerName)
	content, _ := os.ReadFile(marker)
	os.Remove(marker)
	w.want(503, w.api, "PUT", "/api/files/"+hashOf("two"), token, []byte("two"))
	w.want(503, w.api, "PUT", "/api/notes/"+note1, token, map[string]any{"base": id, "files": files("one", "one")})
	w.want(503, w.api, "POST", "/api/files/missing", token, map[string]any{"hashes": []string{hashOf("one")}})
	if w.files.clean(context.Background(), w.store) == nil {
		t.Fatal("cleaned up without the storage")
	}
	os.WriteFile(marker, []byte(randomID()), 0o600) // Another server's folder.
	w.want(503, w.api, "PUT", "/api/files/"+hashOf("two"), token, []byte("two"))
	if _, err := attachFiles(context.Background(), w.store, w.files.folder); err == nil {
		t.Fatal("took over another server's folder")
	}
	os.WriteFile(marker, content, 0o600)

	// A file is lost: never "not found", and the device is asked to send it again.
	student, _ := w.store.StudentByUsername(context.Background(), "anna")
	os.Remove(w.files.path(student.ID, hashOf("one")))
	if answer := w.want(500, w.api, "GET", "/api/files/"+hashOf("one"), token, nil); answer["error"] != "file_lost" {
		t.Fatal(answer)
	}
	missing := w.want(200, w.api, "POST", "/api/files/missing", token, map[string]any{"hashes": []string{hashOf("one")}})
	if len(missing["missing"].([]any)) != 1 {
		t.Fatal(missing)
	}
	w.upload(token, "one")
	if w.read(token, hashOf("one")) != "one" {
		t.Fatal()
	}
}

func TestFilesAreCleanedUpInTime(t *testing.T) {
	w := newWorld(t)
	token := w.student("anna")
	student, _ := w.store.StudentByUsername(context.Background(), "anna")
	has := func(content string) bool { return w.files.has(student.ID, hashOf(content)) }
	id := w.save(token, note1, "", "old")
	w.save(token, note1, id, "new")
	w.want(204, w.api, "DELETE", "/api/notes/"+note1+"/versions", token, nil)
	w.upload(token, "never used", "wanted")
	w.clock = w.clock.Add(23 * time.Hour)
	w.want(200, w.api, "POST", "/api/files/missing", token, map[string]any{"hashes": []string{hashOf("wanted")}})
	w.clock = w.clock.Add(2 * time.Hour)
	w.cleanup()
	if has("never used") || !has("wanted") || !has("old") || !has("new") {
		t.Fatal("after a day")
	}
	w.clock = w.clock.Add(15 * 24 * time.Hour)
	w.cleanup()
	if has("old") || !has("new") {
		t.Fatal("after 15 days")
	}
	// The files of a closed account go 15 days after the account.
	w.store.CloseStudent(context.Background(), student.ID)
	w.clock = w.clock.Add(closingTime + time.Hour)
	w.cleanup()
	if !has("new") {
		t.Fatal("erased too early")
	}
	w.clock = w.clock.Add(unusedFileLife)
	w.cleanup()
	if _, err := os.Stat(filepath.Join(w.files.folder, student.ID)); !os.IsNotExist(err) {
		t.Fatal("the folder is still there")
	}
}

// Several devices save at the same time. Exactly one wins each round, and the others are told.
func TestManyDevicesAtOnce(t *testing.T) {
	w := newWorld(t)
	first := w.student("anna")
	base := w.save(first, note1, "", "start")
	devices := []string{first}
	for range 5 {
		devices = append(devices, w.secondDevice("anna"))
	}
	for round := range 15 {
		var group sync.WaitGroup
		won := make(chan string, len(devices))
		for i, token := range devices {
			content := fmt.Sprintf("round %d, device %d", round, i)
			w.upload(token, content)
			group.Go(func() {
				status, answer, _ := w.ask(w.api, "PUT", "/api/notes/"+note1, token, map[string]any{"base": base, "files": files(content)})
				if status == 200 {
					won <- answer["id"].(string)
				} else if status != http.StatusConflict {
					t.Errorf("got %d %v", status, answer)
				}
			})
		}
		group.Wait()
		if len(won) != 1 {
			t.Fatalf("%d devices won", len(won))
		}
		base = <-won
	}
}

var rounds = 8

func init() {
	if n, err := strconv.Atoi(os.Getenv("NOTETAKE_ROUNDS")); err == nil {
		rounds = n
	}
}

// Random edits, conflicts, lost answers, deletions and cleanups on three devices that follow the design's rules.
// Both sides of every conflict must still be in the history. Drafts that the same device replaced within 10 minutes
// may be gone.
func TestNoWorkIsLost(t *testing.T) {
	for seed := range int64(rounds) {
		w := newWorld(t)
		random := rand.New(rand.NewSource(seed))
		type device struct {
			token, base, text string
			changed           bool
		}
		tokens := []string{w.student("anna"), w.secondDevice("anna"), w.secondDevice("anna")}
		start := w.save(tokens[0], note1, "", "start")
		devices := []*device{}
		for _, token := range tokens {
			devices = append(devices, &device{token: token, base: start, text: "start"})
		}
		text := map[string]string{start: "start"}
		mustExist := map[string]string{}
		for step := range 120 {
			w.clock = w.clock.Add(time.Duration(random.Intn(30)) * time.Minute)
			d := devices[random.Intn(3)]
			if random.Intn(3) > 0 {
				d.text = fmt.Sprintf("%d/%d", seed, step)
				d.changed = true
			}
			if random.Intn(3) == 0 {
				continue // Stays offline.
			}
			current := w.list(d.token, "/api/notes")[0]["id"].(string)
			switch {
			case !d.changed:
				d.base, d.text = current, text[current]
			case current == d.base || current == versionID(files(d.text)):
				id := w.save(d.token, note1, d.base, d.text)
				if random.Intn(4) == 0 {
					w.save(d.token, note1, d.base, d.text) // The answer got lost.
				}
				text[id] = d.text
				d.base, d.changed = id, false
			default:
				w.upload(d.token, d.text)
				mine := w.want(200, w.api, "PUT", "/api/notes/"+note1, d.token, map[string]any{"base": d.base, "files": files(d.text), "historyOnly": true})["id"].(string)
				text[mine] = d.text
				mustExist[mine] = d.text
				if random.Intn(2) == 0 {
					mustExist[current] = text[current] // Replaced on purpose, so it stays in the history.
					w.want(200, w.api, "PUT", "/api/notes/"+note1, d.token, map[string]any{"base": current, "files": files(d.text), "keepOld": true})
					d.base = mine
				} else {
					d.base, d.text = current, text[current]
				}
				d.changed = false
			}
			w.cleanup()
		}
		for id, content := range mustExist {
			got := w.list(tokens[0], "/api/notes/"+note1+"/versions/"+id)
			if w.read(tokens[0], got[0]["hash"].(string)) != content {
				t.Fatalf("seed %d: lost %q", seed, content)
			}
		}
	}
}
