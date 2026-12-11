package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func skipWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
}

func settingsFrom(t *testing.T, args []string) map[string]any {
	t.Helper()
	for i, a := range args {
		if a == "--settings" {
			var m map[string]any
			if err := json.Unmarshal([]byte(args[i+1]), &m); err != nil {
				t.Fatal(err)
			}
			return m
		}
	}
	t.Fatal("no --settings", args)
	return nil
}

func writeUserSettings(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCustomCommandStatusLineIsWrappedNotDropped(t *testing.T) {
	skipWindows(t)
	home(t)
	h, _ := os.UserHomeDir()
	writeUserSettings(t, filepath.Join(h, ".claude", "settings.json"), `{"statusLine":{"type":"command","command":"echo 'it'\"'\"'s mine'","padding":3,"refreshInterval":9}}`)
	args, err := clientArgs(nil, "default", profile(), "/tmp/relay.json")
	if err != nil {
		t.Fatal(err)
	}
	sl, _ := settingsFrom(t, args)["statusLine"].(map[string]any)
	if sl == nil {
		t.Fatal("ggrun status line dropped")
	}
	cmd, _ := sl["command"].(string)
	if !strings.HasSuffix(cmd, shellCommand("--wrap-command", `echo 'it'"'"'s mine'`)) {
		t.Fatal(cmd)
	}
	if sl["padding"] != float64(3) || sl["refreshInterval"] != float64(9) {
		t.Fatal(sl)
	}
}

func TestStatusLineDefaultsAndPrecedence(t *testing.T) {
	skipWindows(t)
	home(t)
	h, _ := os.UserHomeDir()
	writeUserSettings(t, filepath.Join(h, ".claude", "settings.json"), `{"statusLine":{"type":"command","command":"user-cmd"}}`)
	wd, _ := os.Getwd()
	proj := t.TempDir()
	if err := os.Chdir(proj); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	writeUserSettings(t, filepath.Join(".claude", "settings.json"), `{"statusLine":{"type":"command","command":"project-cmd"}}`)
	writeUserSettings(t, filepath.Join(".claude", "settings.local.json"), `{"statusLine":{"type":"command","command":"local-cmd"}}`)
	sl, yield := composedStatusLine("/x/ggrun-client", "n", "")
	if yield || !strings.Contains(sl["command"].(string), "local-cmd") || strings.Contains(sl["command"].(string), "project-cmd") {
		t.Fatal(sl, yield)
	}
	if sl["padding"] != 0 || sl["refreshInterval"] != 2 {
		t.Fatal(sl)
	}
}

func TestNonCommandStatusLineYields(t *testing.T) {
	home(t)
	h, _ := os.UserHomeDir()
	writeUserSettings(t, filepath.Join(h, ".claude", "settings.json"), `{"statusLine":{"type":"static","text":"x"}}`)
	args, err := clientArgs(nil, "default", profile(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := settingsFrom(t, args)["statusLine"]; ok {
		t.Fatal("must yield")
	}
}

func TestProgressOffAddsNoStatusLine(t *testing.T) {
	home(t)
	h, _ := os.UserHomeDir()
	writeUserSettings(t, filepath.Join(h, ".claude", "settings.json"), `{"statusLine":{"type":"command","command":"mine"}}`)
	t.Setenv("GGRUN_CLAUDE_PROGRESS", "0")
	args, err := clientArgs(nil, "default", profile(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := settingsFrom(t, args)["statusLine"]; ok {
		t.Fatal("status line added with progress off")
	}
}

func TestNoCustomStatusLineKeepsPlainCommand(t *testing.T) {
	home(t)
	sl, yield := composedStatusLine("/x/ggrun-client", "n", "")
	if yield || strings.Contains(sl["command"].(string), "wrap-command") {
		t.Fatal(sl)
	}
}

func TestStatusComposesUserOutputFirst(t *testing.T) {
	skipWindows(t)
	home(t)
	var out bytes.Buffer
	// No saved connection: ggrun's line is "ggrun: reconnect needed", offline.
	err := statusTo([]string{"--name", "none", "--wrap-command", `cat | sed 's/.*"k":"\([a-z]*\)".*/\1/' | sed 's/^/\x1b[31m/;s/$/\x1b[0m/'`}, strings.NewReader(`{"k":"stdinvalue"}`), &out)
	if err != nil {
		t.Fatal(err)
	}
	want := "\x1b[31mstdinvalue\x1b[0m | ggrun: reconnect needed\n"
	if out.String() != want {
		t.Fatalf("%q", out.String())
	}
}

func TestStatusMultiLineUserOutputPutsGgrunLast(t *testing.T) {
	skipWindows(t)
	home(t)
	var out bytes.Buffer
	statusTo([]string{"--name", "none", "--wrap-command", `printf 'a\nb\n'`}, strings.NewReader("{}"), &out)
	if out.String() != "a\nb\nggrun: reconnect needed\n" {
		t.Fatalf("%q", out.String())
	}
}

func TestStatusUserFailureOrTimeoutShowsGgrunAlone(t *testing.T) {
	skipWindows(t)
	home(t)
	for _, c := range []string{`echo partial; exit 3`, `sleep 30`, `sleep 30 & wait`} {
		var out bytes.Buffer
		start := time.Now()
		statusTo([]string{"--name", "none", "--wrap-command", c}, strings.NewReader("{}"), &out)
		if out.String() != "ggrun: reconnect needed\n" {
			t.Fatalf("%s: %q", c, out.String())
		}
		if time.Since(start) > 4*time.Second {
			t.Fatalf("%s took %v", c, time.Since(start))
		}
	}
}

func TestStatusWrapCommandB64(t *testing.T) {
	skipWindows(t)
	home(t)
	var out bytes.Buffer
	statusTo([]string{"--name", "none", "--wrap-command-b64", "ZWNobyBoaQ"}, strings.NewReader("{}"), &out) // echo hi
	if out.String() != "hi | ggrun: reconnect needed\n" {
		t.Fatalf("%q", out.String())
	}
}

func TestClaudeConfigDirReplacesHomeSettings(t *testing.T) {
	home(t)
	h, _ := os.UserHomeDir()
	writeUserSettings(t, filepath.Join(h, ".claude", "settings.json"), `{"statusLine":{"type":"command","command":"ignored"}}`)
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if _, custom := userStatusLine(); custom {
		t.Fatal("~/.claude settings used although CLAUDE_CONFIG_DIR is set")
	}
	writeUserSettings(t, filepath.Join(cfg, "settings.json"), `{"statusLine":{"type":"command","command":"mine"}}`)
	if _, custom := userStatusLine(); !custom {
		t.Fatal("CLAUDE_CONFIG_DIR settings not read")
	}
}

func TestOtherUserStatusLineKeysAreKept(t *testing.T) {
	home(t)
	h, _ := os.UserHomeDir()
	writeUserSettings(t, filepath.Join(h, ".claude", "settings.json"), `{"statusLine":{"type":"command","command":"mine","hideVimModeIndicator":true,"refreshInterval":"x"}}`)
	sl, yield := composedStatusLine("/x/ggrun-client", "n", "")
	if yield || sl["hideVimModeIndicator"] != true {
		t.Fatal(sl, yield)
	}
}
