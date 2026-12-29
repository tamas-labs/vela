package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testAPIKey is the API key that testEnv sets.
const testAPIKey = "test-api-key-0123456789"

// generatedKeyEnv returns testEnv without VELA_API_KEY, so that the key comes
// from the database.
func generatedKeyEnv(t *testing.T) map[string]string {
	t.Helper()
	vars := testEnv(t, nil)
	delete(vars, "VELA_API_KEY")
	return vars
}

// runCommand runs vela with args to the end and returns its output.
func runCommand(t *testing.T, vars map[string]string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err = run(context.Background(), args, &out, &errOut, lookup(vars))
	return out.String(), errOut.String(), err
}

// showKey runs vela apikey show, with the flags, and returns the key it
// prints.
func showKey(t *testing.T, vars map[string]string, flags ...string) string {
	t.Helper()
	stdout, stderr, err := runCommand(t, vars, append([]string{"apikey", "show"}, flags...)...)
	if err != nil {
		t.Fatalf("apikey show error = %v; stderr: %s", err, stderr)
	}
	key, ok := strings.CutSuffix(stdout, "\n")
	if !ok || key == "" || strings.Contains(key, "\n") {
		t.Fatalf("apikey show stdout = %q, want the key alone on one line", stdout)
	}
	return key
}

// statusWithKey returns the status of GET /api/v1/version on the daemon of
// vars with key in X-API-Key; no header if key is empty.
func statusWithKey(t *testing.T, vars map[string]string, key string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+vars["VELA_LISTEN_ADDR"]+"/api/v1/version", nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Errorf("GET /api/v1/version: %v", err)
		return 0
	}
	_ = res.Body.Close()
	return res.StatusCode
}

// checkNoKey fails if log holds one of keys.
func checkNoKey(t *testing.T, log string, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if strings.Contains(log, key) {
			t.Errorf("the API key %s is in the log:\n%s", key, log)
		}
	}
}

// TestAPIKeyGenerated follows a key from its creation at the first start
// through show, the requests and a rotate, and checks that no log line holds
// it.
func TestAPIKeyGenerated(t *testing.T) {
	vars := generatedKeyEnv(t)

	// The first start creates the key and tells where to find it.
	_, stderr, err := runUntilListening(t, nil, vars)
	if err != nil {
		t.Fatalf("first run() error = %v", err)
	}
	if !strings.Contains(stderr, `msg="api key created; vela apikey show prints it" component=api`) {
		t.Errorf("first start: no api key created line:\n%s", stderr)
	}
	if !strings.Contains(stderr, "config.APIKey=unset") {
		t.Errorf("first start: the config line does not tell the key is unset:\n%s", stderr)
	}
	logs := stderr

	key := showKey(t, vars)
	if len(key) != 43 {
		t.Errorf("generated key %q has %d characters, want 43", key, len(key))
	}
	if again := showKey(t, vars); again != key {
		t.Errorf("second apikey show = %q, want %q", again, key)
	}

	// The second start reads the same key and creates none.
	var missing, wrong, right int
	_, stderr, err = runUntilListening(t, nil, vars, func() {
		missing = statusWithKey(t, vars, "")
		wrong = statusWithKey(t, vars, key[:len(key)-1]+"x")
		right = statusWithKey(t, vars, key)
	})
	if err != nil {
		t.Fatalf("second run() error = %v", err)
	}
	if missing != http.StatusUnauthorized || wrong != http.StatusUnauthorized || right != http.StatusOK {
		t.Errorf("status without a key %d, with a wrong one %d, with the key %d; want 401, 401, 200", missing, wrong, right)
	}
	if strings.Contains(stderr, "api key created") {
		t.Errorf("second start created a key again:\n%s", stderr)
	}
	logs += stderr

	// rotate prints the new key alone on stdout and the hint on stderr.
	stdout, cmdErr, err := runCommand(t, vars, "apikey", "rotate")
	if err != nil {
		t.Fatalf("apikey rotate error = %v; stderr: %s", err, cmdErr)
	}
	rotated := strings.TrimSuffix(stdout, "\n")
	if rotated == key || len(rotated) != 43 || stdout != rotated+"\n" {
		t.Errorf("apikey rotate stdout = %q, want a new key alone", stdout)
	}
	if !strings.Contains(cmdErr, "restart the daemon") {
		t.Errorf("apikey rotate stderr = %q, want the hint to restart the daemon", cmdErr)
	}
	checkNoKey(t, cmdErr, key, rotated)
	if got := showKey(t, vars); got != rotated {
		t.Errorf("apikey show after rotate = %q, want %q", got, rotated)
	}

	// After a restart the old key no longer works.
	_, stderr, err = runUntilListening(t, nil, vars, func() {
		wrong = statusWithKey(t, vars, key)
		right = statusWithKey(t, vars, rotated)
	})
	if err != nil {
		t.Fatalf("run() after rotate error = %v", err)
	}
	if wrong != http.StatusUnauthorized || right != http.StatusOK {
		t.Errorf("after rotate: old key %d, new key %d; want 401, 200", wrong, right)
	}
	logs += stderr

	checkNoKey(t, logs, key, rotated)
	if !strings.Contains(logs, "path=/api/v1/version status=401") {
		t.Errorf("the 401s are not in the access log, so the check of the log proves little:\n%s", logs)
	}
}

// TestAPIKeyShowBeforeStart checks that show makes the key when the daemon
// has not run yet but its data directory exists, and that the daemon then
// takes that key without creating another.
func TestAPIKeyShowBeforeStart(t *testing.T) {
	vars := generatedKeyEnv(t)
	if err := os.MkdirAll(vars["VELA_DATA_DIR"], 0o750); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runCommand(t, vars, "apikey", "show")
	if err != nil {
		t.Fatalf("apikey show error = %v; stderr: %s", err, stderr)
	}
	key := strings.TrimSuffix(stdout, "\n")
	if !strings.Contains(stderr, "created one") {
		t.Errorf("apikey show stderr = %q, want a note that it created the key", stderr)
	}
	checkNoKey(t, stderr, key)

	var status int
	_, stderr, err = runUntilListening(t, nil, vars, func() { status = statusWithKey(t, vars, key) })
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status with the key of show = %d, want 200", status)
	}
	if strings.Contains(stderr, "api key created") {
		t.Errorf("the daemon created another key:\n%s", stderr)
	}
}

// TestAPIKeyFromConfig checks a key set in the config: show prints it,
// rotate refuses, the daemon takes it and logs only that it is set.
func TestAPIKeyFromConfig(t *testing.T) {
	vars := testEnv(t, nil)
	var right, wrong int
	_, stderr, err := runUntilListening(t, nil, vars, func() {
		right = statusWithKey(t, vars, testAPIKey)
		wrong = statusWithKey(t, vars, "wrong-api-key-0123456789")
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if right != http.StatusOK || wrong != http.StatusUnauthorized {
		t.Errorf("status with the key %d, with a wrong one %d; want 200, 401", right, wrong)
	}
	if !strings.Contains(stderr, "config.APIKey=set") || strings.Contains(stderr, "api key created") {
		t.Errorf("log, want config.APIKey=set and no key created:\n%s", stderr)
	}
	checkNoKey(t, stderr, testAPIKey, "wrong-api-key-0123456789")

	if got := showKey(t, vars); got != testAPIKey {
		t.Errorf("apikey show = %q, want the key of the config", got)
	}
	stdout, _, err := runCommand(t, vars, "apikey", "rotate")
	if err == nil || !strings.Contains(err.Error(), "the API key is set in the config") {
		t.Errorf("apikey rotate error = %v, want one about the config", err)
	}
	if stdout != "" {
		t.Errorf("apikey rotate stdout = %q, want nothing", stdout)
	}
	if err != nil && strings.Contains(err.Error(), testAPIKey) {
		t.Errorf("the error shows the key: %v", err)
	}
}

// TestAPIKeyConfigFlag checks -config before and after the command.
func TestAPIKeyConfigFlag(t *testing.T) {
	vars := generatedKeyEnv(t)
	dataDir := vars["VELA_DATA_DIR"]
	delete(vars, "VELA_DATA_DIR")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("DataDir: "+dataDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	after := showKey(t, vars, "-config", path)
	stdout, stderr, err := runCommand(t, vars, "apikey", "-config", path, "show")
	if err != nil {
		t.Fatalf("apikey -config file show error = %v; stderr: %s", err, stderr)
	}
	if before := strings.TrimSuffix(stdout, "\n"); before != after {
		t.Errorf("the key with -config before the command = %q, after it = %q", before, after)
	}
}

// TestAPIKeyNoEngineLogin checks that the command does not need the login of
// qBittorrent, which only the daemon uses.
func TestAPIKeyNoEngineLogin(t *testing.T) {
	vars := testEnv(t, map[string]string{"VELA_ENGINE": "qbittorrent"})
	if err := os.Mkdir(vars["VELA_DATA_DIR"], 0o750); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runCommand(t, vars, "apikey", "show")
	if err != nil || strings.TrimSpace(stdout) != testAPIKey {
		t.Errorf("apikey show = %q, %v; want the key", stdout, err)
	}
}

// TestAPIKeyNoDataDir checks that a command does not create a missing data
// directory.
func TestAPIKeyNoDataDir(t *testing.T) {
	vars := generatedKeyEnv(t)
	for _, cmd := range []string{"show", "rotate"} {
		_, _, err := runCommand(t, vars, "apikey", cmd)
		if err == nil || !strings.Contains(err.Error(), "does not exist; start the daemon once") {
			t.Errorf("apikey %s error = %v, want one about the missing DataDir", cmd, err)
		}
	}
	if _, err := os.Stat(vars["VELA_DATA_DIR"]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("DataDir after the commands: Stat error = %v, want ErrNotExist", err)
	}
}

func TestAPIKeyUsageErrors(t *testing.T) {
	vars := testEnv(t, nil)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"apikey"}, "missing command, want show or rotate"},
		{[]string{"apikey", "print"}, `unknown command "print"`},
		{[]string{"apikey", "show", "extra"}, `apikey show: unexpected arguments: ["extra"]`},
		{[]string{"apikey", "-nope", "show"}, "flag provided but not defined: -nope"},
		{[]string{"apikey", "show", "-nope"}, "flag provided but not defined: -nope"},
		{[]string{"status"}, `unexpected arguments: ["status"]; see vela -help`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			stdout, _, err := runCommand(t, vars, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one containing %q", err, tc.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
		})
	}

	_, stderr, err := runCommand(t, vars, "apikey", "-help")
	if !errors.Is(err, flag.ErrHelp) || !strings.Contains(stderr, "vela apikey rotate") || !strings.Contains(stderr, "-config file") {
		t.Errorf("apikey -help: error %v, stderr %q; want ErrHelp and the usage", err, stderr)
	}
	_, stderr, err = runCommand(t, vars, "-help")
	if !errors.Is(err, flag.ErrHelp) || !strings.Contains(stderr, "vela apikey show") {
		t.Errorf("-help: error %v, stderr %q; want ErrHelp and the commands", err, stderr)
	}
}
