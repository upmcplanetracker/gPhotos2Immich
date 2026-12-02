package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
		"PORT=0",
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
