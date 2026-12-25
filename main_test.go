package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/web"
)

// TestFatalStartupErrorReachesStdout runs main in a child process with an
// unreadable WEBUI_PASSWORD_FILE and checks that the fatal message is written
// to the process output before it exits. Before the fix the message stayed in
// the log pipe and the container exited with an empty log.
func TestFatalStartupErrorReachesStdout(t *testing.T) {
	if os.Getenv("GPHOTOS2IMMICH_RUN_MAIN") == "1" {
		main()
		return
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFatalStartupErrorReachesStdout$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GPHOTOS2IMMICH_RUN_MAIN=1",
		"DISABLE_WEBUI=false",
		"PORT=8080",
		"WEBUI_PASSWORD_FILE="+filepath.Join(dir, "missing-secret"),
	)
	out, err := cmd.CombinedOutput()

	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("expected exit status 1, got err=%v\noutput:\n%s", err, out)
	}
	for _, want := range []string{">> gPhotos2Immich <<", "Web UI security: read WEBUI_PASSWORD_FILE"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output is missing %q\noutput:\n%s", want, out)
		}
	}
}

func TestWebUIDisabledParsesBooleans(t *testing.T) {
	cases := map[string]struct {
		disabled bool
		err      bool
	}{
		"":      {false, false},
		"true":  {true, false},
		"TRUE":  {true, false},
		"1":     {true, false},
		"yes":   {true, false},
		"false": {false, false},
		"0":     {false, false},
		"off":   {false, false},
		"maybe": {false, true},
	}
	for value, want := range cases {
		t.Setenv("DISABLE_WEBUI", value)
		got, err := webUIDisabled()
		if got != want.disabled || (err != nil) != want.err {
			t.Errorf("DISABLE_WEBUI=%q: got %v, err %v", value, got, err)
		}
	}
}

func TestWebUIPasswordIsRequired(t *testing.T) {
	cases := []struct {
		password, allow string
		ok              bool
	}{
		{"secret", "", true},
		{"secret", "false", true},
		{"", "", false},
		{"", "false", false},
		{"", "true", true},
		{"", "yes", true},
		{"", "maybe", false},
	}
	for _, tc := range cases {
		t.Setenv("WEBUI_ALLOW_NO_PASSWORD", tc.allow)
		if err := checkWebUIPassword(web.Security{Password: tc.password}); (err == nil) != tc.ok {
			t.Errorf("password %q, WEBUI_ALLOW_NO_PASSWORD=%q: %v", tc.password, tc.allow, err)
		}
	}
}
