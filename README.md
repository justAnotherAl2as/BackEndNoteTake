# NoteTake server

The server for [NoteTake](https://github.com/justAnotherAl2as/NoteTake), an open-source note-taking app for students. A school runs it on its own hardware, and students back up and sync their notes to it.

**A project for learning, not for real schools.** The server has accounts, one-time codes, a control page, and stores notes with their history. The NoteTake app can't connect to it yet. Use made-up data only: there are no automatic backups, and nobody has checked it against privacy laws.

The design is in [docs/BACKEND.md](https://github.com/justAnotherAl2as/NoteTake/blob/main/docs/BACKEND.md) of the NoteTake repo.

## Try it

You need [Go](https://go.dev/dl/) 1.27 or newer.

```sh
go build -o notetake-server .    # on Windows: -o notetake-server.exe
./notetake-server serve
```

It prints a setup code. Open http://127.0.0.1:8481, enter the code and pick the admin password.

## Students

Add students on the control page, one by one or as a CSV file. Excel can save a table as CSV:

| name | username | class | limit |
| :--- | :--- | :--- | :--- |
| Anna Berg | anna.berg | 7b | 2GB |
| Jürgen Müller | jmueller | 7b | |

`class` and `limit` are optional. Each new student gets a one-time code that is valid for 7 days, and picks a password with it. Importing a list again updates the students already on it and never removes anyone. Empty classes and limits in the file change nothing.

The same things work as commands. Run `notetake-server` without anything to see them all.

## Settings

`notetake-data/config.json` is made on first start. Restart the server after changing it.

| Setting | Meaning |
| :--- | :--- |
| `name` | The school's name |
| `listen` | IP address and port for the app |
| `admin_listen` | IP address and port for the control page |
| `public_address` | The address students type in, printed next to their codes |
| `default_limit_gb` | Storage limit for new students |
| `tls_cert`, `tls_key` | Certificate files for HTTPS |
| `files_folder` | Where notes are stored, such as a NAS folder. Empty means `files` in the data folder |
| `netbird` | `true` allows plain HTTP on NetBird addresses (100.64.x.x to 100.127.x.x). Only for the demo |
| `behind_proxy` | `true` if a program on the same machine, such as Caddy, adds HTTPS |

Without HTTPS, the server only accepts `127.0.0.1`, and NetBird addresses if `netbird` is on, because passwords would otherwise travel unencrypted.

## Storage

The database stays on the server's own disk. Note files can be on a NAS. On first start, the server puts a small file named `.notetake-storage` into the folder. If that file is missing later, the NAS is probably not connected: the server then refuses to store notes, and apps try again later.

To move the notes, stop the server, set `files_folder`, run `notetake-server storage attach`, copy the content of the old folder and start again.

If you go back to an older snapshot of the machine, go back with the database and the note files together.

## Tests

```sh
go vet ./... && go test ./...
node --test                      # the control page's texts
```

## Licence

[AGPL-3.0-only](LICENSE), with the author credit described in [NOTICE](NOTICE). If you change the server and let others use it, you must offer them your source code. Point `sourceCode` in `api.go` to it.
