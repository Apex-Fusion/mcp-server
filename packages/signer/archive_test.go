//go:build signer_archive

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/bech32"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const packageName = "@apexfusion/vector-mcp-signer"

// TestSignerArchive checks the tarball of npm pack. Then it installs the tarball
// with npx from a loopback registry that has nothing else: no workspace link and
// no published release can replace it.
func TestSignerArchive(t *testing.T) {
	file := os.Getenv("SIGNER_ARCHIVE")
	if file == "" {
		t.Fatal("set SIGNER_ARCHIVE to the tarball that npm pack wrote")
	}
	archive, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	manifest := inspectArchive(t, archive)
	version, _ := manifest["version"].(string)

	digest := sha512.Sum512(archive)
	var downloads atomic.Int32
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + packageName:
			release := maps.Clone(manifest)
			release["dist"] = map[string]any{
				"tarball":   "http://" + r.Host + "/signer.tgz",
				"integrity": "sha512-" + base64.StdEncoding.EncodeToString(digest[:]),
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": packageName, "dist-tags": map[string]any{"latest": version},
				"versions": map[string]any{version: release},
			})
		case "/signer.tgz":
			_, _ = w.Write(archive)
			downloads.Add(1)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(registry.Close)

	root := filepath.Join(t.TempDir(), "vector npx") // a space in each path
	if err := os.MkdirAll(filepath.Join(root, "global"), 0o700); err != nil {
		t.Fatal(err)
	}
	npx, err := exec.LookPath("npx")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	// Each cache is a separate installation. All of them share one HOME.
	npxSigner := func(cache string, env []string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, npx, append([]string{"-y", packageName}, args...)...)
		cmd.Dir = root
		cmd.Env = append([]string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + root,
			"npm_config_registry=" + registry.URL,
			"npm_config_cache=" + filepath.Join(root, cache),
			"npm_config_prefix=" + filepath.Join(root, "global"),
			"npm_config_userconfig=" + filepath.Join(root, "user.npmrc"),
			"npm_config_globalconfig=" + filepath.Join(root, "global.npmrc"),
			"npm_config_audit=false", "npm_config_ignore_scripts=true",
			"npm_config_fetch_retries=0", "npm_config_update_notifier=false",
		}, env...)
		return cmd
	}

	// The key of this run never goes into a message of this test.
	var stderr bytes.Buffer
	keygen := npxSigner("cache-first", nil, "keygen")
	keygen.Stderr = &stderr
	printed, err := keygen.Output()
	match := keygenOutput.FindSubmatch(printed)
	if err != nil || match == nil {
		redacted := regexp.MustCompile(`ed25519e?_sk1[0-9a-z]+`).ReplaceAll(stderr.Bytes(), []byte("<key>"))
		t.Fatalf("npx keygen did not print the documented text: %v\n%s", err, redacted)
	}
	key, address := string(match[1]), string(match[2])
	if downloads.Load() == 0 {
		t.Fatal("npx did not use the tarball of this registry")
	}
	_, seed, err := bech32.DecodeToBase256(key)
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatal("the printed key is not an ed25519_sk value")
	}
	public := []byte(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
	own := append([]byte{0x61}, blake224(public)...)
	if address != encodeBech32(t, "addr", own) {
		t.Fatal("the printed address does not belong to the printed key")
	}

	log := filepath.Join(root, "vector-signer-audit-log.json")
	absent(t, log)
	prior := fmt.Sprintf(`{"timestamp":%q,"txHash":%q,"decision":"signed","netOutflowLovelace":"10000","assetMovements":0}`,
		time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), strings.Repeat("aa", 32))
	if err := os.WriteFile(log, []byte("["+prior+"]"), 0o600); err != nil {
		t.Fatal(err)
	}

	secret := regexp.MustCompile(key + "|" + hex.EncodeToString(seed))
	connect := func(cache string) (*session, func()) {
		cmd := npxSigner(cache, []string{"VECTOR_SIGNER_PRIVATE_KEY=" + key, "VECTOR_SIGNER_ADDRESS=" + address})
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		client := mcp.NewClient(&mcp.Implementation{Name: "npx-test", Version: "1"}, nil)
		connected, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		if err != nil {
			t.Fatalf("npx signer did not start: %v\n%s", err, secret.ReplaceAll(stderr.Bytes(), []byte("<key>")))
		}
		if info := connected.InitializeResult().ServerInfo; info.Name != "vector-mcp-signer" || info.Version != version {
			t.Errorf("server %s %s, package version %s", info.Name, info.Version, version)
		}
		s := &session{t: t, client: connected, secret: secret}
		return s, func() {
			if err := connected.Close(); err != nil {
				t.Errorf("npx signer did not stop cleanly: %v", err)
			}
			s.keptSecrets("stderr", stderr.String())
		}
	}

	first, stop := connect("cache-first")
	list, err := first.client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, strings.TrimPrefix(tool.Name, "vector_signer_"))
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"decode_transaction", "get_address", "get_public_key", "get_spend_limits", "sign"}) {
		t.Fatalf("tools: %q", names)
	}
	contains(t, first.call("get_address", nil), "Signer address: "+address+"\n")
	contains(t, first.call("get_public_key", nil), fmt.Sprintf("Public key (Ed25519, hex): %x\nKey hash (blake2b-224, hex): %x\n", public, blake224(public)))
	tx := transaction([]utxo{{0xbb, 0}}, []output{to(own, 2_000_000)}, 180_000, nil)
	contains(t, first.preview(tx), "would be ALLOWED")
	signed := signedCBOR(t, first.sign(tx))
	if witnesses := vkeys(t, signed); len(witnesses) != 1 || !verified(witnesses[0], public, bodyHash(t, tx)) {
		t.Fatalf("no signature of the printed key: %s", signed)
	}

	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	var priorEntry map[string]any
	if json.Unmarshal(data, &entries) != nil || json.Unmarshal([]byte(prior), &priorEntry) != nil || len(entries) != 2 ||
		!reflect.DeepEqual(entries[0], priorEntry) || entries[1]["txHash"] != hex.EncodeToString(bodyHash(t, tx)) ||
		entries[1]["decision"] != "signed" || entries[1]["netOutflowLovelace"] != "180000" {
		t.Fatalf("audit log:\n%s", data)
	}
	// Each installation reads the same budget, and a read changes nothing.
	sameBudget := func(s *session) {
		t.Helper()
		today := func() string { return time.Now().UTC().Format(time.DateOnly) }
		day := today()
		limits := s.limits()
		if now := today(); now != day { // The read went past midnight.
			day, limits = now, s.limits()
		}
		if after, err := os.ReadFile(log); err != nil || !bytes.Equal(after, data) {
			t.Fatalf("a read changed the log: %v\n%s", err, after)
		}
		total := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry["timestamp"].(string), day) {
				lovelace, _ := strconv.Atoi(entry["netOutflowLovelace"].(string))
				total += lovelace
			}
		}
		contains(t, limits, fmt.Sprintf("Committed today: 0.%06d AP3X", total), "Audit log: "+log+"\n")
	}
	sameBudget(first)
	stop()

	fetched := downloads.Load()
	second, stop := connect("cache-second")
	if downloads.Load() == fetched {
		t.Fatal("the second cache did not fetch the tarball")
	}
	sameBudget(second)
	stop()
}

// inspectArchive checks the content of the tarball and returns its package.json.
// The list of targets does not come from build.mjs: a target that the build
// drops must not also drop from this check.
func inspectArchive(t *testing.T, archive []byte) map[string]any {
	t.Helper()
	posix := []string{"package/build/index.js"}
	for _, target := range []string{"linux-x64", "linux-arm64", "linux-arm", "darwin-x64", "darwin-arm64"} {
		posix = append(posix, "package/build/"+target+"/vector-mcp-signer")
	}
	want := append(slices.Clone(posix), "package/package.json", "package/README.md", "package/LICENSE.md", "package/build/THIRD-PARTY-NOTICES.txt")
	for _, target := range []string{"win32-x64", "win32-arm64", "win32-ia32"} {
		want = append(want, "package/build/"+target+"/vector-mcp-signer.exe")
	}

	compressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	files := tar.NewReader(compressed)
	var names []string
	content := map[string][]byte{}
	for {
		header, err := files.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
		if header.Typeflag != tar.TypeReg || header.Size == 0 {
			t.Errorf("%s is not a file with content", header.Name)
		}
		if mode := header.FileInfo().Mode(); slices.Contains(posix, header.Name) && mode != 0o755 {
			t.Errorf("%s has mode %v, want 0755", header.Name, mode)
		}
		if content[header.Name], err = io.ReadAll(files); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("files in the archive:\n%s", strings.Join(names, "\n"))
	}

	var manifest map[string]any
	if err := json.Unmarshal(content["package/package.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	version, _ := manifest["version"].(string)
	engines, _ := manifest["engines"].(map[string]any)
	if manifest["name"] != packageName || version == "" || manifest["type"] != "module" ||
		manifest["license"] != "Apache-2.0" || engines["node"] != ">=22" ||
		!reflect.DeepEqual(manifest["bin"], map[string]any{"vector-mcp-signer": "./build/index.js"}) {
		t.Errorf("package.json:\n%s", content["package/package.json"])
	}
	// npx must get all of the signer in this tarball and must not run a script.
	for _, field := range []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies", "bundledDependencies", "bundleDependencies"} {
		if _, found := manifest[field]; found {
			t.Errorf("package.json has %s", field)
		}
	}
	scripts, _ := manifest["scripts"].(map[string]any)
	for _, hook := range []string{"preinstall", "install", "postinstall"} {
		if _, found := scripts[hook]; found {
			t.Errorf("package.json has a %s script", hook)
		}
	}

	launcher, err := os.ReadFile("launcher.mjs")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content["package/build/index.js"], launcher) || !bytes.HasPrefix(launcher, []byte("#!/usr/bin/env node\n")) {
		t.Error("build/index.js is not the Node launcher")
	}
	for _, line := range []string{
		`\AVector MCP Signer third-party notices\n`, `(?m)^Go standard library \(go.+\)$`, `(?m)^golang\.org/x/crypto@.+$`,
		`(?m)^github\.com/btcsuite/btcd/btcutil@.+$`, `(?m)^github\.com/modelcontextprotocol/go-sdk@.+$`,
	} {
		if !regexp.MustCompile(line).Match(content["package/build/THIRD-PARTY-NOTICES.txt"]) {
			t.Errorf("the notices have no line that matches %s", line)
		}
	}
	return manifest
}
