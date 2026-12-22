package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain is the server itself in the child process of TestServe.
func TestMain(m *testing.M) {
	if os.Getenv("VECTOR_TEST_SERVE") == "" {
		os.Exit(m.Run())
	}
	main()
}

// TestServe starts the server with no settings, as a self-hoster does, and
// stops it as Docker does.
func TestServe(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self)
	cmd.Env = []string{"VECTOR_TEST_SERVE=1", "PORT=0", "VECTOR_METRICS_ADDR=127.0.0.1:0", "GOCOVERDIR=" + os.Getenv("GOCOVERDIR")}
	log, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var started struct{ Msg string }
	if err := json.NewDecoder(log).Decode(&started); err != nil {
		t.Fatal(err)
	}
	var port int
	if _, err := fmt.Sscanf(started.Msg, "Vector MCP Server listening on port %d", &port); err != nil {
		t.Fatalf("the first log line is %q: %v", started.Msg, err)
	}
	client := http.Client{Timeout: 10 * time.Second}
	res, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"status":"ok"`) {
		t.Fatalf("health: %d %s %v", res.StatusCode, body, err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the server did not stop cleanly: %v", err)
	}
}
