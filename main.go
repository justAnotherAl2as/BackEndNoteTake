// The NoteTake server: lets a school's students back up and sync their notes on the school's own hardware.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"
)

var version = "0.2.0"

const usage = `NoteTake server

Usage: notetake-server [-data folder] <command>

  serve                          Run the server
  student list                   Show all students
  student add <username> <name> [class]
  student import <file.csv>      Add a list. Columns: name, username, class, limit
  student code <username>        Make a new one-time code, also for a forgotten password
  student limit <username> <size>
  student close <username>       Take a student off the list
  student reopen <username>
  storage attach                 Use a new files_folder from config.json, such as after moving to a NAS
  admin reset-password           Forget the control page's password and make a new setup code
  version

The data folder is "notetake-data" here, unless -data or NOTETAKE_SERVER_DATA says otherwise.
`

var errUsage = errors.New("usage")

// How many arguments each command takes: at least and at most.
var commands = map[string][2]int{
	"serve": {0, 0}, "student list": {0, 0}, "student add": {2, 3}, "student import": {1, 1}, "student code": {1, 1},
	"student limit": {2, 2}, "student close": {1, 1}, "student reopen": {1, 1}, "admin reset-password": {0, 0}, "storage attach": {0, 0},
}

func main() {
	folder := os.Getenv("NOTETAKE_SERVER_DATA")
	if folder == "" {
		folder = "notetake-data"
	}
	flag.StringVar(&folder, "data", folder, "")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, folder, flag.Args())
	if errors.Is(err, errUsage) {
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, folder string, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	command, args := args[0], args[1:]
	if command == "version" {
		fmt.Println(version)
		return nil
	}
	if (command == "student" || command == "admin" || command == "storage") && len(args) > 0 {
		command, args = command+" "+args[0], args[1:]
	}
	count, known := commands[command]
	if !known || len(args) < count[0] || len(args) > count[1] {
		return errUsage
	}
	config, err := loadConfig(folder)
	if err != nil {
		return err
	}
	store, err := openStore(folder)
	if err != nil {
		return err
	}
	defer store.Close()

	switch command {
	case "serve":
		return serve(ctx, store, config, config.filesFolder(folder))
	case "storage attach":
		_, err := attachFiles(ctx, store, config.filesFolder(folder))
		if err == nil {
			fmt.Println("Ready. If the old folder had notes, copy its content here before starting the server.")
		}
		return err
	case "admin reset-password":
		code, err := store.NewSetupCode(ctx, true)
		if err == nil {
			printSetupCode(config, code)
		}
		return err
	case "student list":
		return printStudents(ctx, store)
	case "student add":
		n := NewStudent{Username: args[0], Name: args[1]}
		if len(args) > 2 {
			n.Class = args[2]
		}
		code, err := store.AddStudent(ctx, n, config.defaultLimitBytes())
		if err == nil {
			printCodes(code)
		}
		return err
	case "student import":
		content, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		list, err := readStudentList(content)
		if err != nil {
			return err
		}
		result, err := store.Import(ctx, list, config.defaultLimitBytes())
		if err == nil {
			fmt.Printf("%d added, %d already on the list and updated.\n", len(result.Codes), result.Updated)
			for _, name := range result.Closing {
				fmt.Printf("%s is on the list, but the account is closing. Use \"student reopen\" to keep it.\n", name)
			}
			printCodes(result.Codes...)
		}
		return err
	}

	st, err := store.StudentByUsername(ctx, args[0])
	if errors.Is(err, errNotFound) {
		return fmt.Errorf("there is no student %q", args[0])
	}
	if err != nil {
		return err
	}
	switch command {
	case "student code":
		code, err := store.NewCode(ctx, st.ID)
		if err == nil {
			printCodes(code)
		}
		return err
	case "student limit":
		size, err := parseSize(args[1])
		if err != nil {
			return err
		}
		return store.SetLimit(ctx, st.ID, size)
	case "student close":
		return store.CloseStudent(ctx, st.ID)
	default:
		return store.ReopenStudent(ctx, st.ID)
	}
}

func printStudents(ctx context.Context, store *Store) error {
	list, err := store.Students(ctx)
	if err != nil {
		return err
	}
	out := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(out, "USERNAME\tNAME\tCLASS\tUSED\tLIMIT\tSTATUS")
	for _, st := range list {
		fmt.Fprintf(out, "%s\t%s\t%s\t%.1f GB\t%.1f GB\t%s\n", st.Username, st.Name, st.Class, float64(st.UsedBytes)/(1<<30), float64(st.LimitBytes)/(1<<30), status(st))
	}
	return out.Flush()
}

func status(st Student) string {
	switch {
	case st.ClosesAt != 0:
		return "closing on " + time.Unix(st.ClosesAt, 0).Format(time.DateOnly)
	case st.Joined:
		return "active"
	case st.CodeUntil != 0:
		return "code not used yet"
	default:
		return "code expired"
	}
}

func printCodes(codes ...Code) {
	if len(codes) == 0 {
		return
	}
	out := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(out, "USERNAME\tNAME\tCLASS\tCODE")
	for _, c := range codes {
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", c.Username, c.Name, c.Class, c.Code)
	}
	out.Flush()
	fmt.Printf("Each code works once, until %s. Codes can't be shown again.\n", time.Unix(codes[0].ExpiresAt, 0).Format(time.DateOnly))
}

func (c Config) adminURL() string {
	if c.hasTLS() {
		return "https://" + c.AdminListen
	}
	return "http://" + c.AdminListen
}

func printSetupCode(c Config, code string) {
	fmt.Printf("\n  Setup code: %s\n  Open %s and enter it to set the admin password.\n\n", code, c.adminURL())
}

func serve(ctx context.Context, store *Store, config Config, folder string) error {
	files, err := openFiles(ctx, store, folder)
	if err != nil {
		return err
	}
	if err := files.check(); err != nil {
		log.Printf("%v. Students can log in, but not sync. If this folder is new, run \"notetake-server storage attach\".", err)
	}
	code, err := store.NewSetupCode(ctx, false)
	if err != nil {
		return err
	}
	s := newServer(store, config, files)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	failed := make(chan error, 2)
	servers := []*http.Server{{Addr: config.Listen, Handler: s.api()}, {Addr: config.AdminListen, Handler: s.admin()}}
	for _, web := range servers {
		web.ReadHeaderTimeout = 10 * time.Second
		web.ReadTimeout = time.Minute
		web.WriteTimeout = 2 * time.Minute
		web.IdleTimeout = 2 * time.Minute
		go func() {
			if config.hasTLS() {
				failed <- web.ListenAndServeTLS(config.TLSCert, config.TLSKey)
			} else {
				failed <- web.ListenAndServe()
			}
		}()
	}
	go func() {
		for {
			if err := store.Cleanup(ctx); err != nil && ctx.Err() == nil {
				log.Printf("cleanup: %v", err)
			}
			if err := files.clean(ctx, store); err != nil && ctx.Err() == nil {
				log.Printf("cleanup: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	log.Printf("NoteTake server %s. App: %s. Control page: %s", version, config.Listen, config.adminURL())
	if code != "" {
		printSetupCode(config, code)
	}
	select {
	case err = <-failed:
	case <-ctx.Done():
		log.Print("Stopping.")
	}
	end, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, web := range servers {
		web.Shutdown(end)
	}
	return err
}
