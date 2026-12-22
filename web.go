package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// inputError is a mistake in what somebody sent. Code lets the app and the control page say it in the user's language.
type inputError struct{ Code, Who, Message string }

func (e *inputError) Error() string {
	if e.Who != "" {
		return e.Who + ": " + e.Message
	}
	return e.Message
}

func bad(code, who, message string) error { return &inputError{code, who, message} }

var (
	errWrongLogin = errors.New("the username or password is wrong")
	errSignedOut  = errors.New("not signed in")
	errFileLost   = errors.New("a stored file is missing or damaged")
)

type waitError time.Duration

func (waitError) Error() string { return "too many attempts, please wait" }

// answered is the result of handlers that wrote the answer themselves.
type answered struct{}

type handler func(w http.ResponseWriter, r *http.Request) (any, error)

type server struct {
	store   *Store
	config  Config
	files   *fileStore
	limiter *limiter
}

func newServer(store *Store, config Config, files *fileStore) *server {
	return &server{store, config, files, newLimiter(store.now)}
}

// answer turns a handler's result into JSON. Unexpected errors are logged, and the visitor only learns that one happened.
func (s *server) answer(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		result, err := h(w, r)
		if _, done := result.(answered); done && err == nil {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if err == nil && result == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		status, body := http.StatusOK, result
		fail := func(code int, name string) {
			status, body = code, map[string]any{"error": name, "message": err.Error()}
		}
		var input *inputError
		var wait waitError
		var changed *changedError
		var missing *missingError
		switch {
		case err == nil:
		case errors.As(err, &input):
			status, body = http.StatusBadRequest, map[string]any{"error": input.Code, "who": input.Who, "message": input.Message}
		case errors.As(err, &wait):
			seconds := int(math.Ceil(time.Duration(wait).Seconds()))
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			status, body = http.StatusTooManyRequests, map[string]any{"error": "wait", "seconds": seconds, "message": err.Error()}
		case errors.As(err, &changed):
			status, body = http.StatusConflict, map[string]any{"error": "changed", "message": err.Error(), "current": changed.Current}
		case errors.As(err, &missing):
			status, body = http.StatusConflict, map[string]any{"error": "missing_files", "message": err.Error(), "missing": missing.Hashes}
		case errors.Is(err, errFull):
			fail(http.StatusInsufficientStorage, "full")
		case errors.Is(err, errStorage):
			log.Printf("%v", err)
			status, body = http.StatusServiceUnavailable, map[string]any{"error": "storage", "message": errStorage.Error()}
		case errors.Is(err, errFileLost):
			log.Printf("%v", err)
			status, body = http.StatusInternalServerError, map[string]any{"error": "file_lost", "message": errFileLost.Error()}
		case errors.Is(err, errWrongLogin):
			fail(http.StatusUnauthorized, "wrong_login")
		case errors.Is(err, errSignedOut):
			fail(http.StatusUnauthorized, "signed_out")
		case errors.Is(err, errBadCode):
			fail(http.StatusForbidden, "code")
		case errors.Is(err, errTaken):
			fail(http.StatusConflict, "taken")
		case errors.Is(err, errNotFound):
			fail(http.StatusNotFound, "not_found")
		case errors.Is(err, context.Canceled):
			return // The visitor left.
		default:
			log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
			status, body = http.StatusInternalServerError, map[string]any{"error": "server", "message": "something went wrong on the server"}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	}
}

func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	content, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return nil, bad("too_big", "", "this is too big")
	}
	return content, err
}

func readJSON(w http.ResponseWriter, r *http.Request, into any) error {
	return readJSONUpTo(w, r, into, 64<<10)
}

// readLargeJSON is for lists of a note's files.
func readLargeJSON(w http.ResponseWriter, r *http.Request, into any) error {
	return readJSONUpTo(w, r, into, 1<<20)
}

func readJSONUpTo(w http.ResponseWriter, r *http.Request, into any, limit int64) error {
	content, err := readBody(w, r, limit)
	if err != nil {
		return err
	}
	if json.Unmarshal(content, into) != nil {
		return bad("json", "", "the request could not be read")
	}
	return nil
}

// address is who is asking, for limiting guesses.
func (s *server) address(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if s.config.BehindProxy {
		// The last entry is the one our own proxy added. Earlier ones could be made up by the visitor.
		all := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if last := net.ParseIP(strings.TrimSpace(all[len(all)-1])); last != nil {
			return last.String()
		}
	}
	return host
}

const (
	adminName = "admin"
	// A whole school often shares one address, so this only stops floods. Accounts have their own, stricter limits,
	// and codes are far too long to guess.
	sharedAddress = 1000
)

// guessPassword runs a password check with limits. who is the account.
func (s *server) guessPassword(r *http.Request, who string, check func() error) error {
	at := s.address(r)
	rules := []rule{{who + "@" + at, 5}, {who, 30}}
	if who != adminName { // Students' typos must not slow down the admin.
		rules = append(rules, rule{"@" + at, sharedAddress})
	}
	return s.guess(check, rules...)
}

// guessCode limits by address only. Codes belong to nobody until they are right, so a limit for all of them
// together would let one person stop everyone else from joining.
func (s *server) guessCode(r *http.Request, check func() error) error {
	return s.guess(check, rule{"code@" + s.address(r), sharedAddress})
}

// guess counts every attempt that did not succeed, also cancelled ones. Otherwise, cancelling would reset the count.
func (s *server) guess(check func() error, rules ...rule) error {
	if wait := s.limiter.begin(rules...); wait > 0 {
		return waitError(wait)
	}
	err := check()
	if err == nil {
		s.limiter.success(rules...)
	}
	return err
}

func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}
