package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const goodPassword = "correct horse battery"

type world struct {
	*testing.T
	store *Store
	api   http.Handler
	admin http.Handler
	files *fileStore
	clock time.Time
}

func newWorld(t *testing.T) *world {
	store, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	w := &world{T: t, store: store, clock: time.Now()}
	store.now = func() time.Time { return w.clock }
	files, err := openFiles(context.Background(), store, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(store, defaultConfig(), files)
	w.files = files
	w.api, w.admin = s.api(), s.admin()
	return w
}

// ask sends a request and returns the status and the answer. auth is a device token or an admin cookie.
func (w *world) ask(h http.Handler, method, path, auth string, body any) (int, map[string]any, *http.Response) {
	w.Helper()
	content, ok := body.([]byte)
	if !ok && body != nil {
		content, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(content))
	if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
		r.AddCookie(&http.Cookie{Name: adminCookie, Value: auth})
	}
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, r)
	var answer map[string]any
	json.Unmarshal(recorder.Body.Bytes(), &answer)
	return recorder.Code, answer, recorder.Result()
}

func (w *world) want(status int, h http.Handler, method, path, auth string, body any) map[string]any {
	w.Helper()
	got, answer, _ := w.ask(h, method, path, auth, body)
	if got != status {
		w.Fatalf("%s %s: got %d %v, want %d", method, path, got, answer, status)
	}
	return answer
}

func (w *world) add(username string) Code {
	w.Helper()
	code, err := w.store.AddStudent(context.Background(), NewStudent{Username: username, Name: "Test"}, 1<<30)
	if err != nil {
		w.Fatal(err)
	}
	return code
}

func (w *world) join(code, password string) string {
	w.Helper()
	return w.want(200, w.api, "POST", "/api/join", "", map[string]string{"code": code, "password": password, "device": "Laptop"})["token"].(string)
}

func login(username, password string) map[string]string {
	return map[string]string{"username": username, "password": password, "device": "PC"}
}

func TestJoinLoginAndDevices(t *testing.T) {
	w := newWorld(t)
	code := w.add("anna").Code
	w.want(400, w.api, "POST", "/api/join", "", map[string]string{"code": code, "password": "short"})
	laptop := w.join(strings.ToLower(strings.ReplaceAll(code, "-", " ")), goodPassword)
	w.want(403, w.api, "POST", "/api/join", "", map[string]string{"code": code, "password": goodPassword})

	pc := w.want(200, w.api, "POST", "/api/login", "", login(" Anna ", goodPassword))["token"].(string)
	w.want(401, w.api, "POST", "/api/login", "", login("anna", "wrong password"))
	w.want(401, w.api, "GET", "/api/account", "", nil)
	if name := w.want(200, w.api, "GET", "/api/account", pc, nil)["username"]; name != "anna" {
		t.Fatal(name)
	}

	// Bert can't sign out Anna's devices.
	bert := w.join(w.add("bert").Code, goodPassword)
	id, _, _ := w.store.DeviceByToken(context.Background(), laptop)
	w.want(404, w.api, "DELETE", "/api/devices/"+id, bert, nil)
	w.want(204, w.api, "DELETE", "/api/devices/"+id, pc, nil)
	w.want(401, w.api, "GET", "/api/account", laptop, nil)

	// A new password signs out the others, but not the device that changed it.
	other := w.want(200, w.api, "POST", "/api/login", "", login("anna", goodPassword))["token"].(string)
	w.want(401, w.api, "POST", "/api/password", pc, map[string]string{"old": "wrong password", "new": "another long one"})
	w.want(204, w.api, "POST", "/api/password", pc, map[string]string{"old": goodPassword, "new": "another long one"})
	w.want(401, w.api, "GET", "/api/account", other, nil)
	w.want(200, w.api, "GET", "/api/account", pc, nil)
	w.want(204, w.api, "POST", "/api/logout", pc, nil)
	w.want(401, w.api, "GET", "/api/account", pc, nil)
}

func TestResetCodeSignsOutEverything(t *testing.T) {
	w := newWorld(t)
	first := w.add("anna").Code
	old := w.join(first, goodPassword)
	st, _ := w.store.StudentByUsername(context.Background(), "anna")
	code, err := w.store.NewCode(context.Background(), st.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.want(200, w.api, "GET", "/api/account", old, nil) // Nothing changes until the code is used.
	w.join(code.Code, "a brand new password")
	w.want(401, w.api, "GET", "/api/account", old, nil)
	w.want(401, w.api, "POST", "/api/login", "", login("anna", goodPassword))
	w.want(200, w.api, "POST", "/api/login", "", login("anna", "a brand new password"))
}

func TestThingsRunOut(t *testing.T) {
	w := newWorld(t)
	late := w.add("late").Code
	token := w.join(w.add("anna").Code, goodPassword)
	w.clock = w.clock.Add(codeLife + time.Minute)
	w.want(403, w.api, "POST", "/api/join", "", map[string]string{"code": late, "password": goodPassword})
	w.want(200, w.api, "GET", "/api/account", token, nil)
	w.clock = w.clock.Add(deviceIdleLife - time.Hour) // Used in between, so still signed in.
	w.want(200, w.api, "GET", "/api/account", token, nil)
	w.clock = w.clock.Add(deviceIdleLife + time.Minute)
	w.want(401, w.api, "GET", "/api/account", token, nil)
}

func TestOneCodeWorksOnceAtTheSameTime(t *testing.T) {
	w := newWorld(t)
	code := w.add("anna").Code
	var group sync.WaitGroup
	var mu sync.Mutex
	joined := 0
	for range 8 {
		group.Go(func() {
			status, _, _ := w.ask(w.api, "POST", "/api/join", "", map[string]string{"code": code, "password": goodPassword})
			mu.Lock()
			defer mu.Unlock()
			if status == 200 {
				joined++
			} else if status != 403 {
				t.Errorf("got %d", status)
			}
		})
	}
	group.Wait()
	if joined != 1 {
		t.Fatalf("%d joined", joined)
	}
}

func TestGuessingGetsSlower(t *testing.T) {
	w := newWorld(t)
	w.join(w.add("anna").Code, goodPassword)
	w.join(w.add("bert").Code, goodPassword)
	for range 5 {
		w.want(401, w.api, "POST", "/api/login", "", login("anna", "wrong password"))
	}
	w.want(429, w.api, "POST", "/api/login", "", login("anna", goodPassword))
	w.want(200, w.api, "POST", "/api/login", "", login("bert", goodPassword)) // Others are not affected.
	w.clock = w.clock.Add(firstWait)
	w.want(200, w.api, "POST", "/api/login", "", login("anna", goodPassword))
	w.want(401, w.api, "POST", "/api/login", "", login("anna", "wrong password"))
	w.want(200, w.api, "POST", "/api/login", "", login("anna", goodPassword))
}

func TestCancelledGuessesStillCount(t *testing.T) {
	s := newWorld(t)
	srv := newServer(s.store, defaultConfig(), s.files)
	r := httptest.NewRequest("POST", "/", nil)
	for range 5 {
		srv.guessPassword(r, "x", func() error { return context.Canceled })
	}
	var wait waitError
	if err := srv.guessPassword(r, "x", func() error { return nil }); !errors.As(err, &wait) {
		t.Fatal(err)
	}
}

func TestAdmin(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	for _, path := range []string{"/control/students"} {
		w.want(401, w.admin, "GET", path, "", nil)
		w.want(401, w.admin, "POST", path, "", map[string]string{"username": "eve", "name": "Eve"})
	}
	old, _ := w.store.NewSetupCode(ctx, false)
	setup, _ := w.store.NewSetupCode(ctx, false) // A restart replaces the code.
	w.want(403, w.admin, "POST", "/control/setup", "", map[string]string{"code": old, "password": goodPassword})
	status, _, response := w.ask(w.admin, "POST", "/control/setup", "", map[string]string{"code": setup, "password": goodPassword})
	if status != 204 {
		t.Fatal(status)
	}
	cookie := response.Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("the admin cookie is not protected")
	}
	w.want(403, w.admin, "POST", "/control/setup", "", map[string]string{"code": setup, "password": goodPassword})
	if again, _ := w.store.NewSetupCode(ctx, false); again != "" {
		t.Fatal("made a setup code although a password is set")
	}

	code := w.want(200, w.admin, "POST", "/control/students", cookie.Value, map[string]string{"username": "Anna", "name": "Anna B", "limit": "2GB"})["code"].(string)
	w.want(409, w.admin, "POST", "/control/students", cookie.Value, map[string]string{"username": "anna", "name": "Anna C"})
	student := w.join(code, goodPassword)
	w.want(401, w.admin, "GET", "/control/students", student, nil) // A student's token is no admin login.
	w.want(401, w.api, "GET", "/api/account", cookie.Value, nil)

	r := httptest.NewRequest("POST", "/control/logout", nil)
	r.AddCookie(cookie)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	recorder := httptest.NewRecorder()
	w.admin.ServeHTTP(recorder, r)
	if recorder.Code != 403 {
		t.Fatalf("another website could send requests: %d", recorder.Code)
	}

	w.clock = w.clock.Add(adminIdleLife + time.Second)
	w.want(401, w.admin, "GET", "/control/students", cookie.Value, nil)
	w.store.NewSetupCode(ctx, true)
	w.want(401, w.admin, "POST", "/control/login", "", map[string]string{"password": goodPassword})
}

func TestClosing(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	token := w.join(w.add("anna").Code, goodPassword)
	w.add("never")
	anna, _ := w.store.StudentByUsername(ctx, "anna")
	never, _ := w.store.StudentByUsername(ctx, "never")
	if w.store.CloseStudent(ctx, never.ID) != nil || w.store.CloseStudent(ctx, anna.ID) != nil {
		t.Fatal("could not close")
	}
	if _, err := w.store.Student(ctx, never.ID); !errors.Is(err, errNotFound) {
		t.Fatal("an unused account should be gone at once")
	}
	if w.want(200, w.api, "GET", "/api/account", token, nil)["closesAt"].(float64) == 0 {
		t.Fatal("the app is not told")
	}
	if _, err := w.store.NewCode(ctx, anna.ID); err != nil { // Forgot the password, still needs the notes.
		t.Fatal(err)
	}
	w.clock = w.clock.Add(closingTime - time.Hour)
	w.store.Cleanup(ctx)
	if _, err := w.store.Student(ctx, anna.ID); err != nil {
		t.Fatal("closed too early")
	}
	w.clock = w.clock.Add(2 * time.Hour)
	w.store.Cleanup(ctx)
	if _, err := w.store.Student(ctx, anna.ID); !errors.Is(err, errNotFound) {
		t.Fatal("not removed")
	}
}

func TestImport(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	// Semicolons, Windows-1252 and German titles, as German Excel saves it.
	list, err := readStudentList([]byte("Name;Benutzername;Klasse;Speicher\r\nJ\xfcrgen M\xfcller;JMueller;7b;1,5 GB\r\n;;;\r\nAnna;anna;7b;\r\n"))
	if err != nil || len(list) != 2 || list[0].Name != "Jürgen Müller" || list[0].LimitBytes != 3<<29 {
		t.Fatal(list, err)
	}
	result, err := w.store.Import(ctx, list, 1<<30)
	if err != nil || len(result.Codes) != 2 {
		t.Fatal(result, err)
	}
	w.join(result.Codes[1].Code, goodPassword)
	list, _ = readStudentList([]byte("\xef\xbb\xbfusername,name,class\nanna,Anna Berg,8b\nnew,New,8b\n"))
	result, err = w.store.Import(ctx, list, 1<<30)
	if err != nil || len(result.Codes) != 1 || result.Updated != 1 {
		t.Fatal(result, err)
	}
	anna, _ := w.store.StudentByUsername(ctx, "anna")
	if !anna.Joined || anna.Class != "8b" || anna.Devices != 1 {
		t.Fatal(anna)
	}
	// A file without classes leaves them alone.
	list, _ = readStudentList([]byte("username,name\nanna,Anna Berg\n"))
	w.store.Import(ctx, list, 1<<30)
	if anna, _ = w.store.StudentByUsername(ctx, "anna"); anna.Class != "8b" {
		t.Fatal("the import removed the class")
	}
	// One bad line: nothing is added.
	list, _ = readStudentList([]byte("username,name\nfine,Fine\nnot ok,Bad\n"))
	if _, err := w.store.Import(ctx, list, 1<<30); err == nil {
		t.Fatal("accepted a bad line")
	}
	if _, err := w.store.StudentByUsername(ctx, "fine"); !errors.Is(err, errNotFound) {
		t.Fatal("half a list was imported")
	}
}

func TestSizes(t *testing.T) {
	for text, want := range map[string]int64{"2GB": 2 << 30, "500 mb": 500 << 20, "1,5": 3 << 29} {
		if got, err := parseSize(text); err != nil || got != want {
			t.Error(text, got, err)
		}
	}
	for _, text := range []string{"", "-1", "0", "NaN", "Inf", "lots", "99999999GB"} {
		if _, err := parseSize(text); err == nil {
			t.Error("accepted", text)
		}
	}
}

func TestPlainHTTPIsOnlyForSafeAddresses(t *testing.T) {
	for address, ok := range map[string]bool{"127.0.0.1:1": true, "100.90.1.2:1": true, "0.0.0.0:1": false, "192.168.1.5:1": false, "[::]:1": false, ":1": false} {
		c := defaultConfig()
		c.Listen = address
		c.NetBird = true
		if (c.check() == nil) != ok {
			t.Error(address, c.check())
		}
	}
}

func TestNetBirdNeedsItsSwitch(t *testing.T) {
	c := defaultConfig()
	c.Listen = "100.90.1.2:1"
	if c.check() == nil {
		t.Fatal("plain HTTP on 100.64.0.0/10 without the switch")
	}
}

func TestOneStudentCantSlowDownTheSchool(t *testing.T) {
	w := newWorld(t)
	code := w.add("anna").Code
	for range 100 {
		w.want(403, w.api, "POST", "/api/join", "", map[string]string{"code": "wrong", "password": goodPassword})
	}
	w.join(code, goodPassword)
}

func TestImportNamesClosingStudents(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.join(w.add("anna").Code, goodPassword)
	anna, _ := w.store.StudentByUsername(ctx, "anna")
	w.store.CloseStudent(ctx, anna.ID)
	result, err := w.store.Import(ctx, []NewStudent{{Username: "anna", Name: "Anna Berg"}}, 1<<30)
	if err != nil || len(result.Closing) != 1 || result.Closing[0] != "Anna Berg" || result.Updated != 0 {
		t.Fatal(result, err)
	}
}

func TestSecretsAreNotStored(t *testing.T) {
	w := newWorld(t)
	code := w.add("anna").Code
	token := w.join(code, goodPassword)
	var all string
	rows, _ := w.store.db.Query("SELECT token_hash FROM devices UNION SELECT password_hash FROM students UNION SELECT hash FROM codes")
	defer rows.Close()
	for rows.Next() {
		var v string
		rows.Scan(&v)
		all += v + "\n"
	}
	if strings.Contains(all, token) || strings.Contains(all, goodPassword) || !strings.Contains(all, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Fatal(all)
	}
}
