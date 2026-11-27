package discovery

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"parkee/staging-platform/internal/config"
	"parkee/staging-platform/internal/store"
)

func TestContainerName(t *testing.T) {
	d := New(config.Discovery{Services: []string{"watersheep", "fisherman"}})
	auto := config.Automation{ContainerInfix: "automation-"}

	got, err := d.ContainerName(store.ServerStaging, "dev-04", "watersheep", auto)
	if err != nil || got != "watersheep-dev-04" {
		t.Fatalf("staging: got (%q, %v), want watersheep-dev-04", got, err)
	}
	got, err = d.ContainerName(store.ServerAutomation, "0vt", "fisherman", auto)
	if err != nil || got != "fisherman-automation-0vt" {
		t.Fatalf("automation: got (%q, %v), want fisherman-automation-0vt", got, err)
	}

	cases := []struct {
		server, env, svc string
	}{
		{store.ServerStaging, "dev-04", "wbo"},
		{store.ServerStaging, "dev-04", "postgres"},
		{store.ServerStaging, "../x", "watersheep"},
		{store.ServerStaging, "a b", "watersheep"},
		{store.ServerStaging, "", "watersheep"},
		{"unknown", "dev-04", "watersheep"},
	}
	for _, tc := range cases {
		if name, err := d.ContainerName(tc.server, tc.env, tc.svc, auto); err == nil {
			t.Fatalf("expected error for (%q, %q, %q), got %q", tc.server, tc.env, tc.svc, name)
		}
	}
}

func TestFetchLogs_StagingArgsAndStreams(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" > " + argsFile + "\n" +
		"echo 'stdout line 1'\n" +
		"echo 'stderr line 2' >&2\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := New(config.Discovery{DockerBin: bin, Services: []string{"watersheep", "fisherman"}})
	out, trunc, err := d.FetchLogs(context.Background(), store.ServerStaging, "dev-04", "watersheep", config.Automation{}, LogOptions{
		Tail:       0,
		Since:      "15m",
		Timestamps: true,
	})
	if err != nil {
		t.Fatalf("FetchLogs: %v", err)
	}
	if trunc {
		t.Fatal("expected trunc=false")
	}
	if !strings.Contains(out, "stdout line 1") || !strings.Contains(out, "stderr line 2") {
		t.Fatalf("expected both stdout and stderr, got %q", out)
	}
	rawArgs, _ := os.ReadFile(argsFile)
	gotArgs := strings.TrimSpace(string(rawArgs))
	wantArgs := "logs --tail 200 --since 15m --timestamps watersheep-dev-04"
	if gotArgs != wantArgs {
		t.Fatalf("args: got %q, want %q", gotArgs, wantArgs)
	}

	// Tail above MaxLogTail is clamped.
	_, _, err = d.FetchLogs(context.Background(), store.ServerStaging, "dev-04", "watersheep", config.Automation{}, LogOptions{Tail: 9999})
	if err != nil {
		t.Fatalf("FetchLogs clamp: %v", err)
	}
	rawArgs, _ = os.ReadFile(argsFile)
	if got := strings.TrimSpace(string(rawArgs)); got != "logs --tail 1000 watersheep-dev-04" {
		t.Fatalf("clamped args: got %q", got)
	}

	// Invalid since is rejected.
	if _, _, err := d.FetchLogs(context.Background(), store.ServerStaging, "dev-04", "watersheep", config.Automation{}, LogOptions{Since: "15m;id"}); err == nil {
		t.Fatal("expected invalid since error")
	}
}

func TestFetchLogs_AutomationSSH(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "ssh.txt")
	sshBin := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + argsFile + "\n" +
		"echo 'auto log line'\n"
	if err := os.WriteFile(sshBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := New(config.Discovery{Services: []string{"watersheep", "fisherman"}})
	auto := config.Automation{
		Host:           "10.20.3.142",
		ContainerInfix: "automation-",
		SSH: config.AutomationSSH{
			User:           "parkee",
			Port:           22,
			Bin:            sshBin,
			KnownHostsPath: filepath.Join(dir, "known_hosts"),
		},
	}
	out, _, err := d.FetchLogs(context.Background(), store.ServerAutomation, "0vt", "fisherman", auto, LogOptions{Tail: 100})
	if err != nil {
		t.Fatalf("FetchLogs automation: %v", err)
	}
	if strings.TrimSpace(out) != "auto log line" {
		t.Fatalf("got %q", out)
	}
	raw, _ := os.ReadFile(argsFile)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	last := lines[len(lines)-1]
	wantCmd := "docker 'logs' '--tail' '100' 'fisherman-automation-0vt'"
	if last != wantCmd {
		t.Fatalf("remote cmd: got %q, want %q", last, wantCmd)
	}
}

func TestFetchLogs_Truncation(t *testing.T) {
	oldMax := maxLogBytes
	maxLogBytes = 64
	t.Cleanup(func() { maxLogBytes = oldMax })

	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\n" +
		"i=0; while [ $i -lt 20 ]; do echo '0123456789abcdef0123456789abcdef'; i=$((i+1)); done\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := New(config.Discovery{DockerBin: bin, Services: []string{"watersheep"}})
	out, trunc, err := d.FetchLogs(context.Background(), store.ServerStaging, "dev-04", "watersheep", config.Automation{}, LogOptions{})
	if err != nil {
		t.Fatalf("FetchLogs truncated: %v", err)
	}
	if !trunc {
		t.Fatal("expected truncated=true")
	}
	if len(out) != 64 {
		t.Fatalf("len(out): got %d, want 64", len(out))
	}
}

func TestFetchLogs_ErrorExit(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho 'Error response from daemon: No such container: watersheep-dev-04' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := New(config.Discovery{DockerBin: bin, Services: []string{"watersheep"}})
	_, _, err := d.FetchLogs(context.Background(), store.ServerStaging, "dev-04", "watersheep", config.Automation{}, LogOptions{})
	if err == nil || !strings.Contains(err.Error(), "No such container") {
		t.Fatalf("expected stderr detail in error, got %v", err)
	}
}

func TestStreamLogs_IncrementalAndCancel(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\n" +
		"echo 'line-1'\n" +
		"echo 'line-2'\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := New(config.Discovery{DockerBin: bin, Services: []string{"watersheep"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var got []string
	done := make(chan error, 1)
	go func() {
		done <- d.StreamLogs(ctx, store.ServerStaging, "dev-04", "watersheep", config.Automation{}, LogOptions{Tail: 50}, func(line string) error {
			mu.Lock()
			got = append(got, line)
			n := len(got)
			mu.Unlock()
			if n >= 2 {
				cancel()
			}
			return nil
		})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected context cancel error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StreamLogs did not stop promptly on context cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) < 2 || got[0] != "line-1" || got[1] != "line-2" {
		t.Fatalf("unexpected lines: %v", got)
	}
}
