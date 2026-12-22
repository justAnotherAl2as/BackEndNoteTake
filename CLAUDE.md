# NoteTake server: instructions for AI assistants

The Go server that schools run for the NoteTake app. The design is `docs/BACKEND.md` in the NoteTake repo. It wins over this code: if they disagree, ask the owner or fix the code, and update the design when a decision changes.

- `store.go`: SQLite database. Never edit a released schema step, add a new one.
- `secrets.go`: codes, tokens and password hashing. `limiter.go`: slows down guessing.
- `notes.go`: versions, history and storage limits. `files.go`: note files on disk or NAS. `sync.go`: the requests for both.
- `web.go`: shared by both servers. `api.go`: for the app. `admin.go`: for the control page in `admin/`.
- `main.go`: commands and startup. `studentlist.go`: CSV import. `config.go`: settings.

Rules:

- Codes and tokens are stored only as hashes and shown once. Never log codes, tokens, passwords, names or note content.
- The control page has no build step and no outside files. All its texts are in `admin/text.js`, in English and German ("du"). Put names into the page with `textContent`, never as HTML.
- Mistakes in user input use `bad(code, …)`. Codes that the control page can get need a text in `admin/text.js`.
- Students must never lose work. A file is on disk before the database mentions it, and its record goes before the file is deleted. Storage trouble is never answered with "not found". After changing `notes.go`, also run `NOTETAKE_ROUNDS=150 go test -run NoWork`.
- No cgo, so the server stays one file that can be built for Linux on any PC: `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath .`
- Before committing: `gofmt -l .`, `go vet ./...`, `go test ./...`, `node --test`.
- The repo is meant to be public: no secrets, local paths or personal data. Commits use the owner's GitHub noreply email.
- Write docs and texts in plain, direct English.
