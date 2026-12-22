package main

import (
	"errors"
	"net/http"
	"strings"
)

const (
	apiVersion = 1
	sourceCode = "https://github.com/justAnotherAl2as/BackEndNoteTake"
)

// api is what the NoteTake app talks to.
func (s *server) api() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/info", s.answer(s.info))
	mux.HandleFunc("POST /api/join", s.answer(s.join))
	mux.HandleFunc("POST /api/login", s.answer(s.login))
	mux.HandleFunc("POST /api/logout", s.answer(s.signedIn(s.logout)))
	mux.HandleFunc("GET /api/account", s.answer(s.signedIn(s.account)))
	mux.HandleFunc("POST /api/password", s.answer(s.signedIn(s.changePassword)))
	mux.HandleFunc("GET /api/devices", s.answer(s.signedIn(s.devices)))
	mux.HandleFunc("DELETE /api/devices/{id}", s.answer(s.signedIn(s.removeDevice)))
	mux.HandleFunc("GET /api/notes", s.answer(s.signedIn(s.listNotes)))
	mux.HandleFunc("PUT /api/notes/{id}", s.answer(s.signedIn(s.saveNote)))
	mux.HandleFunc("DELETE /api/notes/{id}", s.answer(s.signedIn(s.deleteNote)))
	mux.HandleFunc("GET /api/notes/{id}/versions", s.answer(s.signedIn(s.listVersions)))
	mux.HandleFunc("DELETE /api/notes/{id}/versions", s.answer(s.signedIn(s.forgetHistory)))
	mux.HandleFunc("GET /api/notes/{id}/versions/{version}", s.answer(s.signedIn(s.versionFiles)))
	mux.HandleFunc("POST /api/files/missing", s.answer(s.signedIn(s.missingFiles)))
	mux.HandleFunc("PUT /api/files/{hash}", s.answer(s.signedIn(s.putFile)))
	mux.HandleFunc("GET /api/files/{hash}", s.answer(s.signedIn(s.getFile)))
	// The AGPL gives everyone who uses the server the right to its source code.
	mux.Handle("GET /source", http.RedirectHandler(sourceCode, http.StatusFound))
	return headers(mux)
}

type session struct{ device, student string }

func (s *server) signedIn(h func(http.ResponseWriter, *http.Request, session) (any, error)) handler {
	return func(w http.ResponseWriter, r *http.Request) (any, error) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			return nil, errSignedOut
		}
		device, student, err := s.store.DeviceByToken(r.Context(), token)
		if errors.Is(err, errNotFound) {
			return nil, errSignedOut
		}
		if err != nil {
			return nil, err
		}
		return h(w, r, session{device, student})
	}
}

func (s *server) info(http.ResponseWriter, *http.Request) (any, error) {
	return map[string]any{"product": "NoteTake", "name": s.config.Name, "version": version, "api": []int{apiVersion}, "accounts": "list"}, nil
}

type accountInfo struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	Name       string `json:"name"`
	LimitBytes int64  `json:"limitBytes"`
	ClosesAt   int64  `json:"closesAt"`
	UsedBytes  int64  `json:"usedBytes"`
	OldBytes   int64  `json:"oldBytes"` // The part of UsedBytes that is history, trash and unfinished uploads.
}

func (s *server) accountInfo(r *http.Request, id string) (any, error) {
	st, err := s.store.Student(r.Context(), id)
	if err != nil {
		return nil, err
	}
	current, err := s.store.CurrentBytes(r.Context(), id)
	return accountInfo{st.ID, st.Username, st.Name, st.LimitBytes, st.ClosesAt, st.UsedBytes, max(st.UsedBytes-current, 0)}, err
}

func (s *server) welcome(r *http.Request, id, token string) (any, error) {
	account, err := s.accountInfo(r, id)
	return map[string]any{"token": token, "account": account}, err
}

// join uses a one-time code to pick a password. The same request resets a forgotten one.
func (s *server) join(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Code, Password, Device string }
	if err := readJSON(w, r, &in); err != nil {
		return nil, err
	}
	if err := checkPasswordRules(in.Password); err != nil {
		return nil, err
	}
	var id, token string
	err := s.guessCode(r, func() error {
		if err := s.store.CodeWorks(r.Context(), in.Code); err != nil {
			return err
		}
		hash, err := hashPassword(r.Context(), in.Password)
		if err != nil {
			return err
		}
		id, token, err = s.store.UseCode(r.Context(), in.Code, hash, in.Device)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.welcome(r, id, token)
}

func (s *server) login(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Username, Password, Device string }
	if err := readJSON(w, r, &in); err != nil {
		return nil, err
	}
	username := strings.ToLower(strings.TrimSpace(in.Username))
	if len(username) > 64 {
		return nil, errWrongLogin
	}
	var id, token string
	err := s.guessPassword(r, "student "+username, func() error {
		var hash string
		var err error
		if id, hash, err = s.store.PasswordHash(r.Context(), username); err != nil {
			return err
		}
		if err := matches(r, hash, in.Password); err != nil {
			return err
		}
		token, err = s.store.AddDevice(r.Context(), id, hash, in.Device)
		if errors.Is(err, errNotFound) {
			return errWrongLogin
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.welcome(r, id, token)
}

// matches is checkPassword with a wrong password as an error.
func matches(r *http.Request, hash, password string) error {
	ok, err := checkPassword(r.Context(), hash, password)
	if err == nil && !ok {
		err = errWrongLogin
	}
	return err
}

func (s *server) logout(_ http.ResponseWriter, r *http.Request, me session) (any, error) {
	return nil, s.store.RemoveDevice(r.Context(), me.student, me.device)
}

func (s *server) account(_ http.ResponseWriter, r *http.Request, me session) (any, error) {
	return s.accountInfo(r, me.student)
}

func (s *server) changePassword(w http.ResponseWriter, r *http.Request, me session) (any, error) {
	var in struct{ Old, New string }
	if err := readJSON(w, r, &in); err != nil {
		return nil, err
	}
	if err := checkPasswordRules(in.New); err != nil {
		return nil, err
	}
	st, err := s.store.Student(r.Context(), me.student)
	if err != nil {
		return nil, err
	}
	return nil, s.guessPassword(r, "student "+st.Username, func() error {
		_, hash, err := s.store.PasswordHash(r.Context(), st.Username)
		if err != nil {
			return err
		}
		if err := matches(r, hash, in.Old); err != nil {
			return err
		}
		next, err := hashPassword(r.Context(), in.New)
		if err != nil {
			return err
		}
		err = s.store.ChangePassword(r.Context(), me.student, hash, next, me.device)
		if errors.Is(err, errNotFound) {
			return errWrongLogin
		}
		return err
	})
}

func (s *server) devices(_ http.ResponseWriter, r *http.Request, me session) (any, error) {
	return s.store.Devices(r.Context(), me.student, me.device)
}

func (s *server) removeDevice(_ http.ResponseWriter, r *http.Request, me session) (any, error) {
	return nil, s.store.RemoveDevice(r.Context(), me.student, r.PathValue("id"))
}
