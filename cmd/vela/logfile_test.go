package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// logFileEnv is testEnv with a LogFile in a directory of its own.
func logFileEnv(t *testing.T, extra map[string]string) (vars map[string]string, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "vela.log")
	vars = testEnv(t, extra)
	vars["VELA_LOG_FILE"] = path
	return vars, path
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunLogFile(t *testing.T) {
	vars, path := logFileEnv(t, nil)
	for range 2 { // the second run appends
		_, stderr, err := runUntilListening(t, nil, vars)
		if err != nil {
			t.Fatal(err)
		}
		if want := "vela: logging to " + path + "\n"; stderr != want {
			t.Errorf("stderr = %q, want only %q", stderr, want)
		}
	}
	msgs := messages(readLog(t, path))
	if msgs[0] != "starting" || msgs[len(msgs)-1] != "stopped" {
		t.Errorf("messages = %v, want starting to stopped", msgs)
	}
	if n := len(slices.DeleteFunc(msgs, func(m string) bool { return m != "stopped" })); n != 2 {
		t.Errorf("%d stopped lines, want 2", n)
	}
}

// The reason of a failed start is in the log file too: main prints it only to
// stderr.
func TestRunLogFileError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-mounted")
	vars, path := logFileEnv(t, map[string]string{"VELA_DOWNLOAD_DIR": missing})
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), nil, &stdout, &stderr, lookup(vars))
	if err == nil || !strings.Contains(err.Error(), missing+" does not exist") {
		t.Fatalf("run() error = %v, want a does not exist error", err)
	}
	log := readLog(t, path)
	if msgs := messages(log); !slices.Equal(msgs, []string{"exiting with an error"}) || !strings.Contains(log, missing+" does not exist") {
		t.Errorf("log = %q, want one line with the error", log)
	}
}

func TestRunLogFileCannotOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "vela.log")
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), nil, &stdout, &stderr, lookup(testEnv(t, map[string]string{"VELA_LOG_FILE": path})))
	if err == nil || !strings.Contains(err.Error(), "LogFile: open "+path) {
		t.Fatalf("run() error = %v, want a LogFile error", err)
	}
	if stderr.Len() != 0 {
		t.Errorf("log = %q, want nothing: the daemon must not start", stderr.String())
	}
}

// A missing login of qBittorrent is in the log file too.
func TestRunLogFileNoLogin(t *testing.T) {
	vars, path := logFileEnv(t, map[string]string{"VELA_ENGINE": "qbittorrent"})
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), nil, &stdout, &stderr, lookup(vars)); err == nil {
		t.Fatal("run() without the login: error = nil, want an error")
	}
	if log := readLog(t, path); !strings.Contains(log, "QBittorrent.Password is empty") {
		t.Errorf("log = %q, want the missing password", log)
	}
}

// The commands leave the log file to the daemon.
func TestCommandsDoNotLogToFile(t *testing.T) {
	vars, path := logFileEnv(t, nil)
	delete(vars, "VELA_API_KEY")
	if err := os.Mkdir(vars["VELA_DATA_DIR"], 0o750); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCommand(t, vars, "apikey", "show"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCommand(t, vars, "watch", "rescan"); err == nil {
		t.Fatal("watch rescan succeeded without a daemon")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Stat(log file) = %v, want it missing", err)
	}
}
