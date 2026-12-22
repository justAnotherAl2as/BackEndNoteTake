package main

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"net/http"
)

//go:embed admin
var adminFiles embed.FS

const adminCookie = "notetake_admin"

// admin is the control page and the requests it makes. It runs on its own port.
func (s *server) admin() http.Handler {
	files, err := fs.Sub(adminFiles, "admin")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(files))
	mux.HandleFunc("GET /control/state", s.answer(s.adminState))
	mux.HandleFunc("POST /control/setup", s.answer(s.adminSetup))
	mux.HandleFunc("POST /control/login", s.answer(s.adminLogin))
	mux.HandleFunc("POST /control/logout", s.answer(s.adminOnly(s.adminLogout)))
	mux.HandleFunc("GET /control/students", s.answer(s.adminOnly(s.listStudents)))
	mux.HandleFunc("POST /control/students", s.answer(s.adminOnly(s.addStudent)))
	mux.HandleFunc("POST /control/import", s.answer(s.adminOnly(s.importStudents)))
	mux.HandleFunc("POST /control/students/{id}/code", s.answer(s.adminOnly(s.newCode)))
	mux.HandleFunc("POST /control/students/{id}/limit", s.answer(s.adminOnly(s.setLimit)))
	mux.HandleFunc("POST /control/students/{id}/signout", s.answer(s.adminOnly(s.onStudent((*Store).SignOutAll))))
	mux.HandleFunc("POST /control/students/{id}/close", s.answer(s.adminOnly(s.onStudent((*Store).CloseStudent))))
	mux.HandleFunc("POST /control/students/{id}/reopen", s.answer(s.adminOnly(s.onStudent((*Store).ReopenStudent))))
	mux.Handle("GET /source", http.RedirectHandler(sourceCode, http.StatusFound))
	// Refuses requests that another website makes the admin's browser send.
	return headers(http.NewCrossOriginProtection().Handler(mux))
}

func (s *server) adminSession(r *http.Request) error {
	cookie, err := r.Cookie(adminCookie)
	if err != nil {
		return errSignedOut
	}
	err = s.store.UseAdminSession(r.Context(), cookie.Value)
	if errors.Is(err, errNotFound) {
		return errSignedOut
	}
	return err
}

func (s *server) adminOnly(h handler) handler {
	return func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := s.adminSession(r); err != nil {
			return nil, err
		}
		return h(w, r)
	}
}

func (s *server) setAdminCookie(w http.ResponseWriter, token string) {
	cookie := http.Cookie{Name: adminCookie, Value: token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: s.config.hasTLS() || s.config.BehindProxy}
	if token == "" {
		cookie.MaxAge = -1
	}
	http.SetCookie(w, &cookie)
}

// adminState tells the page which screen to show: "setup", "login" or "ready".
func (s *server) adminState(_ http.ResponseWriter, r *http.Request) (any, error) {
	hash, err := s.store.AdminPasswordHash(r.Context())
	if err != nil {
		return nil, err
	}
	state := map[string]any{"screen": "login", "name": s.config.Name}
	if hash == "" {
		state["screen"] = "setup"
		return state, nil
	}
	err = s.adminSession(r)
	if errors.Is(err, errSignedOut) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	state["screen"] = "ready"
	state["version"] = version
	state["storage"] = "ok"
	if err := errors.Join(s.files.check(), s.files.checkSpace()); err != nil {
		state["storage"] = "unavailable"
	}
	state["address"] = s.config.PublicAddress
	state["defaultLimitBytes"] = s.config.defaultLimitBytes()
	return state, nil
}

func (s *server) adminSetup(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Code, Password string }
	if err := readJSON(w, r, &in); err != nil {
		return nil, err
	}
	if err := checkPasswordRules(in.Password); err != nil {
		return nil, err
	}
	return nil, s.guessCode(r, func() error {
		if err := s.store.SetupCodeWorks(r.Context(), in.Code); err != nil {
			return err
		}
		hash, err := hashPassword(r.Context(), in.Password)
		if err != nil {
			return err
		}
		token, err := s.store.UseSetupCode(r.Context(), in.Code, hash)
		if err == nil {
			s.setAdminCookie(w, token)
		}
		return err
	})
}

func (s *server) adminLogin(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Password string }
	if err := readJSON(w, r, &in); err != nil {
		return nil, err
	}
	return nil, s.guessPassword(r, adminName, func() error {
		hash, err := s.store.AdminPasswordHash(r.Context())
		if err != nil {
			return err
		}
		if err := matches(r, hash, in.Password); err != nil {
			return err
		}
		token, err := s.store.AddAdminSession(r.Context(), hash)
		if errors.Is(err, errNotFound) {
			return errWrongLogin
		}
		if err == nil {
			s.setAdminCookie(w, token)
		}
		return err
	})
}

func (s *server) adminLogout(w http.ResponseWriter, r *http.Request) (any, error) {
	cookie, err := r.Cookie(adminCookie)
	if err != nil {
		return nil, errSignedOut
	}
	s.setAdminCookie(w, "")
	return nil, s.store.EndAdminSession(r.Context(), cookie.Value)
}

func (s *server) listStudents(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.store.Students(r.Context())
}

func (s *server) addStudent(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Username, Name, Class, Limit string }
	if err := readJSON(w, r, &in); err != nil {
		return nil, err
	}
	n := NewStudent{Username: in.Username, Name: in.Name, Class: in.Class}
	if in.Limit != "" {
		var err error
		if n.LimitBytes, err = parseSize(in.Limit); err != nil {
			return nil, bad("limit", "", err.Error())
		}
	}
	return s.store.AddStudent(r.Context(), n, s.config.defaultLimitBytes())
}

func (s *server) importStudents(w http.ResponseWriter, r *http.Request) (any, error) {
	content, err := readBody(w, r, 5<<20)
	if err != nil {
		return nil, err
	}
	list, err := readStudentList(content)
	if err != nil {
		return nil, err
	}
	return s.store.Import(r.Context(), list, s.config.defaultLimitBytes())
}

func (s *server) newCode(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.store.NewCode(r.Context(), r.PathValue("id"))
}

func (s *server) setLimit(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Limit string }
	if err := readJSON(w, r, &in); err != nil {
		return nil, err
	}
	size, err := parseSize(in.Limit)
	if err != nil {
		return nil, bad("limit", "", err.Error())
	}
	return nil, s.store.SetLimit(r.Context(), r.PathValue("id"), size)
}

func (s *server) onStudent(do func(*Store, context.Context, string) error) handler {
	return func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return nil, do(s.store, r.Context(), r.PathValue("id"))
	}
}
