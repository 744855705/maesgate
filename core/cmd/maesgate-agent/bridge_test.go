package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBridgeArgsFlexibleOrderAndPassthrough(t *testing.T) {
	action, host, extra, err := parseBridgeArgs([]string{"up", "--host", "Codex", "--executor-id", "codex-2", "--dry-run"})
	if err != nil {
		t.Fatalf("parseBridgeArgs: %v", err)
	}
	if action != "up" || host != "codex" {
		t.Fatalf("got action=%q host=%q, want up/codex", action, host)
	}
	if strings.Join(extra, " ") != "--executor-id codex-2 --dry-run" {
		t.Fatalf("unexpected passthrough: %v", extra)
	}

	action2, host2, extra2, err := parseBridgeArgs([]string{"--host=opencode", "status", "--executor-id", "oc-1"})
	if err != nil {
		t.Fatalf("parseBridgeArgs (--host=): %v", err)
	}
	if action2 != "status" || host2 != "opencode" || strings.Join(extra2, " ") != "--executor-id oc-1" {
		t.Fatalf("unexpected reversed parse: action=%q host=%q extra=%v", action2, host2, extra2)
	}

	if _, _, _, err := parseBridgeArgs([]string{"restart", "--host", "codex"}); err == nil {
		t.Fatalf("expected error on unknown action")
	}
	if _, _, _, err := parseBridgeArgs([]string{"up", "--host"}); err == nil {
		t.Fatalf("expected error on missing --host value")
	}
}

func TestBridgeCommandDispatchesUnifiedNodeScriptAndListsInstalled(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, ".maesgate-agent")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAESGATE_AGENT_STATE_DIR", stateDir)

	// Install fake codex and opencode bridge scripts in standard host plugin dirs.
	for _, host := range []string{"codex", "opencode"} {
		scriptPath := filepath.Join(home, "."+host, "maesgate", host+"-maesgate-bridge", "bin", host+"-maesgate-bridge.mjs")
		if err := os.MkdirAll(filepath.Dir(scriptPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", host, err)
		}
		body := "console.log(JSON.stringify({host:" + `"` + host + `"` + ",argv:process.argv.slice(2)}));\n"
		if err := os.WriteFile(scriptPath, []byte(body), 0o755); err != nil {
			t.Fatalf("write %s script: %v", host, err)
		}
	}

	// 1. `bridge list` discovers both installed hosts with accurate auto_start tags.
	var listOut, listErr bytes.Buffer
	eList := newEnv(&listOut, &listErr)
	if code := runWithEnv(context.Background(), eList, []string{"bridge", "list"}); code != 0 {
		t.Fatalf("bridge list exited %d: %s", code, listErr.String())
	}
	var listResp struct {
		OK      bool `json:"ok"`
		Bridges []struct {
			Host      string `json:"host"`
			AutoStart string `json:"auto_start"`
			StartCmd  string `json:"start_command"`
		} `json:"bridges"`
	}
	if err := json.Unmarshal(listOut.Bytes(), &listResp); err != nil {
		t.Fatalf("parse bridge list json: %v (raw=%s)", err, listOut.String())
	}
	if !listResp.OK || len(listResp.Bridges) != 2 {
		t.Fatalf("expected 2 bridges, got %+v", listResp)
	}
	if listResp.Bridges[0].Host != "codex" || listResp.Bridges[0].AutoStart != "manual" || listResp.Bridges[0].StartCmd != "maesgate-agent bridge up --host codex" {
		t.Fatalf("unexpected codex bridge entry: %+v", listResp.Bridges[0])
	}
	if listResp.Bridges[1].Host != "opencode" || listResp.Bridges[1].AutoStart != "native_plugin" {
		t.Fatalf("unexpected opencode bridge entry: %+v", listResp.Bridges[1])
	}

	// 2. `bridge up --host codex --executor-id codex-a` invokes codex script with `up --executor-id codex-a`.
	var runOut, runErr bytes.Buffer
	eRun := newEnv(&runOut, &runErr)
	if code := runWithEnv(context.Background(), eRun, []string{"bridge", "up", "--host", "codex", "--executor-id", "codex-a"}); code != 0 {
		t.Fatalf("bridge up --host codex exited %d: %s", code, runErr.String())
	}
	var invoked struct {
		Host string   `json:"host"`
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(runOut.Bytes()), &invoked); err != nil {
		t.Fatalf("parse bridge stdout: %v (raw=%s)", err, runOut.String())
	}
	if invoked.Host != "codex" || strings.Join(invoked.Argv, " ") != "up --executor-id codex-a" {
		t.Fatalf("unexpected invocation payload: %+v", invoked)
	}

	// 3. `bridge up --host dsh` explains DSH auto-starts natively.
	var dshOut, dshErr bytes.Buffer
	eDSH := newEnv(&dshOut, &dshErr)
	if code := runWithEnv(context.Background(), eDSH, []string{"bridge", "up", "--host", "dsh"}); code == 0 {
		t.Fatalf("expected non-zero exit for dsh")
	}
	if !strings.Contains(dshErr.String(), "原生插件") {
		t.Fatalf("expected native plugin hint for dsh, got: %s", dshErr.String())
	}

	// 4. `bridge up --host unknown` returns a clear install hint.
	var missOut, missErr bytes.Buffer
	eMiss := newEnv(&missOut, &missErr)
	if code := runWithEnv(context.Background(), eMiss, []string{"bridge", "up", "--host", "unknown"}); code == 0 {
		t.Fatalf("expected non-zero exit for uninstalled host")
	}
	if !strings.Contains(missErr.String(), "maesgate-agent install") {
		t.Fatalf("expected install hint for missing host, got: %s", missErr.String())
	}
}
