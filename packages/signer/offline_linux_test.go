//go:build signer_archive && linux && (amd64 || arm64)

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/unix"
)

// Apply the restriction to the child before exec, not to the test runner.
// A network attempt must fail this test even if the caller ignores the error.
func TestOfflineBinary(t *testing.T) {
	if mode := os.Getenv("TEST_SIGNER_OFFLINE_CHILD"); mode != "" {
		runtime.LockOSThread()
		filter := [...]unix.SockFilter{
			{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}, // seccomp_data.nr
			{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_SOCKET, Jf: 1},
			{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_KILL_PROCESS},
			{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
		}
		program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&program)), 0, 0); err != nil {
			t.Fatal(err)
		}
		runtime.KeepAlive(filter)
		arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
		bin := filepath.Join("build", "linux-"+arch, "vector-mcp-signer")
		args := []string{bin}
		if mode == "keygen" {
			args = append(args, "keygen")
		}
		t.Fatal(unix.Exec(bin, args, os.Environ()))
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	keygen := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOfflineBinary$")
	keygen.Env = []string{"TEST_SIGNER_OFFLINE_CHILD=keygen"}
	if err := keygen.Run(); err != nil { // discard all keygen output
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOfflineBinary$")
	cmd.Env = []string{
		"TEST_SIGNER_OFFLINE_CHILD=stdio",
		"VECTOR_SIGNER_MNEMONIC=" + strings.Repeat("abandon ", 11) + "about",
		"VECTOR_SIGNER_AUDIT_LOG_PATH=" + filepath.Join(t.TempDir(), "audit.json"),
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "offline", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	}()
	// One synthetic input. The signer must not even try to resolve it.
	transaction := "84a30081825820" + strings.Repeat("11", 32) + "00018182581d61" + strings.Repeat("22", 28) + "1a001e8480021a00030d40a0f5f6"
	for _, tc := range []struct{ name, want string }{
		{"get_address", "Signer address: addr1"}, {"get_public_key", "Key hash (blake2b-224"},
		{"decode_transaction", "would be ALLOWED"}, {"sign", "Signed CBOR:"},
		{"get_spend_limits", "SIGNED 2.200000 AP3X"},
	} {
		params := &mcp.CallToolParams{Name: "vector_signer_" + tc.name}
		if tc.name == "decode_transaction" || tc.name == "sign" {
			params.Arguments = map[string]string{"txCbor": transaction}
		}
		r, err := session.CallTool(ctx, params)
		if err != nil || r.IsError || len(r.Content) != 1 || !strings.Contains(r.Content[0].(*mcp.TextContent).Text, tc.want) {
			t.Fatalf("%s failed with network access disabled: %v", tc.name, err)
		}
	}
}
