// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package logging

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
)

func TestPanicRecorder(t *testing.T) {
	rec := panics.registerPlugin("test")

	output := []string{
		"panic: test",
		"  stack info",
	}

	for _, line := range output {
		rec(line)
	}

	expected := fmt.Sprintf(pluginPanicOutput, "test", strings.Join(output, "\n"))

	res := PluginPanics()
	if len(res) == 0 {
		t.Fatal("no output")
	}

	if res[0] != expected {
		t.Fatalf("expected: %q\ngot: %q", expected, res[0])
	}
}

func TestPanicLimit(t *testing.T) {
	rec := panics.registerPlugin("test")

	rec("panic: test")

	for i := 0; i < 200; i++ {
		rec(fmt.Sprintf("LINE: %d", i))
	}

	res := PluginPanics()
	// take the extra content into account
	max := strings.Count(pluginPanicOutput, "\n") + panics.maxLines
	for _, out := range res {
		found := strings.Count(out, "\n")
		if found > max {
			t.Fatalf("expected no more than %d lines, got: %d", max, found)
		}
	}
}

var panicTestHandshake = plugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "TF_PANIC_TEST_PLUGIN",
	MagicCookieValue: "1",
}

type panicTestGRPCPlugin struct {
	plugin.Plugin
}

func (p *panicTestGRPCPlugin) GRPCServer(_ *plugin.GRPCBroker, _ *grpc.Server) error {
	return nil
}

func (p *panicTestGRPCPlugin) GRPCClient(_ context.Context, _ *plugin.GRPCBroker, _ *grpc.ClientConn) (interface{}, error) {
	return struct{}{}, nil
}

func TestPanicHandlerCleansUpPluginClients(t *testing.T) {
	if os.Getenv("TF_PANIC_TEST_CHILD") == "1" {
		if pidFile := os.Getenv("TF_PANIC_CHILD_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			os.Exit(2)
		}
		defer ln.Close()
		if addrFile := os.Getenv("TF_PANIC_CHILD_ADDR_FILE"); addrFile != "" {
			_ = os.WriteFile(addrFile, []byte(ln.Addr().String()), 0o600)
		}
		// Ensure orphaned helper processes cannot outlive test timeouts.
		go func() {
			time.Sleep(10 * time.Second)
			os.Exit(0)
		}()
		plugin.Serve(&plugin.ServeConfig{
			HandshakeConfig: panicTestHandshake,
			Plugins:         map[string]plugin.Plugin{"noop": &panicTestGRPCPlugin{}},
			GRPCServer:      plugin.DefaultGRPCServer,
		})
		return
	}

	if os.Getenv("TF_PANIC_TEST_PARENT") == "1" {
		var childEnv []string
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "TF_PANIC_TEST_PARENT=") {
				childEnv = append(childEnv, entry)
			}
		}
		childEnv = append(childEnv, "TF_PANIC_TEST_CHILD=1")

		cmd := exec.Command(os.Args[0], "-test.run=^TestPanicHandlerCleansUpPluginClients$")
		cmd.Env = childEnv
		client := plugin.NewClient(&plugin.ClientConfig{
			HandshakeConfig:  panicTestHandshake,
			Plugins:          map[string]plugin.Plugin{"noop": &panicTestGRPCPlugin{}},
			Cmd:              cmd,
			SkipHostEnv:      true,
			AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
			Managed:          true,
			Logger:           hclog.NewNullLogger(),
		})
		if _, err := client.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "client start failed: %v\n", err)
			os.Exit(2)
		}
		if _, err := client.Client(); err != nil {
			fmt.Fprintf(os.Stderr, "client connect failed: %v\n", err)
			os.Exit(3)
		}
		defer PanicHandler()
		panic("simulated crash for plugin cleanup")
	}

	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "child.pid")
	addrFile := filepath.Join(tmpDir, "child.addr")

	cmd := exec.Command(os.Args[0], "-test.run=^TestPanicHandlerCleansUpPluginClients$")
	cmd.Env = append(
		os.Environ(),
		"TF_PANIC_TEST_PARENT=1",
		"TF_PANIC_CHILD_PID_FILE="+pidFile,
		"TF_PANIC_CHILD_ADDR_FILE="+addrFile,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 11 {
		t.Fatalf("expected exit code 11 from PanicHandler, got err=%v, stderr:\n%s", err, stderr.String())
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read child pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("invalid child pid %q: %v", string(pidBytes), err)
	}
	t.Cleanup(func() {
		if proc, findErr := os.FindProcess(pid); findErr == nil {
			_ = proc.Kill()
		}
	})

	addrBytes, err := os.ReadFile(addrFile)
	if err != nil {
		t.Fatalf("failed to read child probe address: %v", err)
	}
	addr := strings.TrimSpace(string(addrBytes))

	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, dialErr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if dialErr != nil {
			return
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatalf("child plugin process (pid %d, addr %s) is still running after PanicHandler exited", pid, addr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
