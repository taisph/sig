/*
 * Copyright 2019 Tais P. Hansen
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

var sigBinaryPath string

func TestMain(m *testing.M) {
	if mode := os.Getenv("SIG_TEST_HELPER"); mode != "" {
		os.Exit(runHelper(mode))
	}

	for _, key := range []string{envRedeliverInterval, envRedeliverSignals, envVerbose} {
		_ = os.Unsetenv(key)
	}

	tmpDir, err := os.MkdirTemp("", "sig-test-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create temp dir: %v\n", err)
		os.Exit(1)
	}

	bin := filepath.Join(tmpDir, "sig")
	buildArgs := []string{"build"}
	if raceEnabled {
		buildArgs = append(buildArgs, "-race")
	}
	buildArgs = append(buildArgs, "-o", bin, ".")
	build := exec.Command("go", buildArgs...)
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to build sig binary: %v\n%s\n", err, out)
		_ = os.RemoveAll(tmpDir)
		os.Exit(1)
	}
	sigBinaryPath = bin

	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

func runHelper(mode string) int {
	switch mode {
	case "trap-wait-exit":
		sigCh := make(chan os.Signal, 64)
		signal.Notify(sigCh, unix.SIGTERM)
		fmt.Println("READY")
		var deadline <-chan time.Time
		timeout := time.After(5 * time.Second)
		for {
			select {
			case osSig := <-sigCh:
				fmt.Printf("SIG:%s\n", signalName(osSig.(syscall.Signal)))
				if deadline == nil {
					deadline = time.After(300 * time.Millisecond)
				}
			case <-deadline:
				return 0
			case <-timeout:
				return 1
			}
		}

	case "drop-first-n":
		target := unix.SignalNum(os.Getenv("SIG_HELPER_TARGET"))
		if target == 0 {
			target = unix.SIGTERM
		}
		exitOn, err := strconv.Atoi(os.Getenv("SIG_HELPER_EXIT_ON"))
		if err != nil || exitOn <= 0 {
			exitOn = 3
		}
		sigCh := make(chan os.Signal, 32)
		signal.Notify(sigCh, unix.SIGTERM, unix.SIGUSR1, unix.SIGUSR2)
		fmt.Println("READY")
		count := 0
		timeout := time.After(5 * time.Second)
		for {
			select {
			case osSig := <-sigCh:
				s := osSig.(syscall.Signal)
				fmt.Printf("SIG:%s\n", signalName(s))
				if s == target {
					count++
					if count >= exitOn {
						return 0
					}
				}
			case <-timeout:
				return 1
			}
		}

	case "exit-code":
		code, err := strconv.Atoi(os.Getenv("SIG_HELPER_EXIT_CODE"))
		if err != nil {
			return 1
		}
		return code

	case "default-term":
		signal.Reset(unix.SIGTERM)
		fmt.Println("READY")
		time.Sleep(5 * time.Second)
		return 0

	case "echo-args":
		for _, a := range os.Args[1:] {
			fmt.Println(a)
		}
		return 0

	case "subreaper-exec":
		binPath := os.Getenv("SIG_BINARY_PATH")
		if binPath == "" {
			fmt.Fprintln(os.Stderr, "missing SIG_BINARY_PATH")
			return 1
		}
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			fmt.Fprintf(os.Stderr, "prctl failed: %v\n", err)
			return 1
		}
		var env []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "SIG_TEST_HELPER=") {
				env = append(env, kv)
			}
		}
		env = append(env, "SIG_TEST_HELPER=grandchild-reap")
		argv := append([]string{binPath}, os.Args[1:]...)
		if err := unix.Exec(binPath, argv, env); err != nil {
			fmt.Fprintf(os.Stderr, "exec failed: %v\n", err)
			return 1
		}
		return 1

	case "grandchild-reap":
		parentCmd := exec.Command(os.Args[0])
		parentCmd.Env = append(os.Environ(), "SIG_TEST_HELPER=orphan-parent")
		out, err := parentCmd.Output()
		if err != nil {
			fmt.Fprintf(os.Stderr, "orphan-parent failed: %v\n", err)
			return 1
		}
		grandchildPid, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			fmt.Fprintf(os.Stderr, "bad grandchild pid %q: %v\n", string(out), err)
			return 1
		}
		// Wait until sig reaps the orphaned grandchild (kill(pid, 0) returns ESRCH only after reaping).
		reaped := false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if err := unix.Kill(grandchildPid, 0); errors.Is(err, unix.ESRCH) {
				reaped = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !reaped {
			fmt.Fprintf(os.Stderr, "grandchild pid %d was not reaped by sig\n", grandchildPid)
			return 1
		}
		fmt.Println("REAPED")

		sigCh := make(chan os.Signal, 16)
		signal.Notify(sigCh, unix.SIGTERM, unix.SIGCHLD)
		fmt.Println("READY")
		timeout := time.After(5 * time.Second)
		for {
			select {
			case osSig := <-sigCh:
				s := osSig.(syscall.Signal)
				fmt.Printf("SIG:%s\n", signalName(s))
				if s == unix.SIGTERM {
					return 0
				}
			case <-timeout:
				return 1
			}
		}

	case "orphan-parent":
		gc := exec.Command(os.Args[0])
		gc.Env = append(os.Environ(), "SIG_TEST_HELPER=orphan-grandchild")
		if err := gc.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "start orphan-grandchild failed: %v\n", err)
			return 1
		}
		fmt.Println(gc.Process.Pid)
		_ = gc.Process.Release()
		return 0

	case "orphan-grandchild":
		time.Sleep(30 * time.Millisecond)
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		return 1
	}
}

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string {
		return m[k]
	}
}

func TestParseConfigDefaultsAndFlags(t *testing.T) {
	var stderr bytes.Buffer
	cfg, err := parseConfig([]string{"php", "artisan", "queue:work", "--quiet"}, mapEnv(nil), &stderr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.redeliverInterval != 0 {
		t.Fatalf("expected interval 0, got %v", cfg.redeliverInterval)
	}
	if !reflect.DeepEqual(cfg.redeliverSignals, map[syscall.Signal]struct{}{unix.SIGTERM: {}}) {
		t.Fatalf("unexpected default signals: %v", cfg.redeliverSignals)
	}
	if cfg.verbose {
		t.Fatal("expected verbose false by default")
	}
	if cfg.cmdName != "php" || !reflect.DeepEqual(cfg.cmdArgs, []string{"artisan", "queue:work", "--quiet"}) {
		t.Fatalf("unexpected command: %q %v", cfg.cmdName, cfg.cmdArgs)
	}

	stderr.Reset()
	cfg, err = parseConfig(
		[]string{"--redeliver-interval", "5s", "--redeliver-signals", "term, SIGINT, usr1", "--verbose", "--", "echo", "-redeliver-interval=bad"},
		mapEnv(nil),
		&stderr,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.redeliverInterval != 5*time.Second {
		t.Fatalf("expected 5s, got %v", cfg.redeliverInterval)
	}
	wantSigs := map[syscall.Signal]struct{}{
		unix.SIGTERM: {},
		unix.SIGINT:  {},
		unix.SIGUSR1: {},
	}
	if !reflect.DeepEqual(cfg.redeliverSignals, wantSigs) {
		t.Fatalf("unexpected signals: got %v, want %v", cfg.redeliverSignals, wantSigs)
	}
	if !cfg.verbose {
		t.Fatal("expected verbose true")
	}
	if cfg.cmdName != "echo" || !reflect.DeepEqual(cfg.cmdArgs, []string{"-redeliver-interval=bad"}) {
		t.Fatalf("unexpected command after --: %q %v", cfg.cmdName, cfg.cmdArgs)
	}
}

func TestParseConfigEnvAndPrecedence(t *testing.T) {
	var stderr bytes.Buffer
	env := mapEnv(map[string]string{
		envRedeliverInterval: "2s",
		envRedeliverSignals:  "usr1, SIGQUIT",
		envVerbose:           "true",
	})

	cfg, err := parseConfig([]string{"true"}, env, &stderr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.redeliverInterval != 2*time.Second {
		t.Fatalf("expected 2s, got %v", cfg.redeliverInterval)
	}
	wantSigs := map[syscall.Signal]struct{}{
		unix.SIGUSR1: {},
		unix.SIGQUIT: {},
	}
	if !reflect.DeepEqual(cfg.redeliverSignals, wantSigs) {
		t.Fatalf("unexpected signals: %v", cfg.redeliverSignals)
	}
	if !cfg.verbose {
		t.Fatal("expected verbose true from env")
	}

	// CLI flags override env vars, including resetting interval to 0 and overriding invalid env values.
	invalidEnv := mapEnv(map[string]string{
		envRedeliverInterval: "not-a-duration",
		envRedeliverSignals:  "SIGBOGUS",
		envVerbose:           "not-a-bool",
	})
	cfg, err = parseConfig(
		[]string{"--redeliver-interval=0", "--redeliver-signals=SIGTERM", "--verbose=false", "true"},
		invalidEnv,
		&stderr,
	)
	if err != nil {
		t.Fatalf("CLI override should ignore invalid env vars, got error: %v", err)
	}
	if cfg.redeliverInterval != 0 || cfg.verbose {
		t.Fatalf("expected CLI overrides to apply, got interval=%v verbose=%v", cfg.redeliverInterval, cfg.verbose)
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "missing command", args: []string{}},
		{name: "negative flag interval", args: []string{"--redeliver-interval=-1s", "true"}},
		{name: "too small flag interval", args: []string{"--redeliver-interval=1ms", "true"}},
		{name: "invalid env interval", args: []string{"true"}, env: map[string]string{envRedeliverInterval: "abc"}},
		{name: "negative env interval", args: []string{"true"}, env: map[string]string{envRedeliverInterval: "-5s"}},
		{name: "too small env interval", args: []string{"true"}, env: map[string]string{envRedeliverInterval: "1ns"}},
		{name: "invalid env verbose", args: []string{"true"}, env: map[string]string{envVerbose: "maybe"}},
		{name: "unknown signal", args: []string{"--redeliver-signals=SIGBOGUS", "true"}},
		{name: "empty signal list", args: []string{"--redeliver-signals=", "true"}},
		{name: "trailing comma signal", args: []string{"--redeliver-signals=SIGTERM,", "true"}},
		{name: "disallowed SIGCHLD", args: []string{"--redeliver-signals=SIGCHLD", "true"}},
		{name: "disallowed SIGKILL", args: []string{"--redeliver-signals=SIGKILL", "true"}},
		{name: "disallowed SIGSTOP", args: []string{"--redeliver-signals=SIGSTOP", "true"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			_, err := parseConfig(tc.args, mapEnv(tc.env), &stderr)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	var stderr bytes.Buffer
	_, err := parseConfig([]string{"--help"}, mapEnv(nil), &stderr)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("expected flag.ErrHelp, got %v", err)
	}
}

type runningSig struct {
	cmd     *exec.Cmd
	linesCh chan string
	stderr  *bytes.Buffer
}

func startSigProcess(t *testing.T, helperMode string, extraEnv map[string]string, sigArgs ...string) *runningSig {
	t.Helper()

	args := append([]string{}, sigArgs...)
	args = append(args, os.Args[0])

	cmd := exec.Command(sigBinaryPath, args...)
	env := append(os.Environ(), "SIG_TEST_HELPER="+helperMode)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	return startRunningCmd(t, cmd)
}

func startRunningCmd(t *testing.T, cmd *exec.Cmd) *runningSig {
	t.Helper()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe failed: %v", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start %s: %v", cmd.Path, err)
	}

	linesCh := make(chan string, 64)
	go func() {
		defer close(linesCh)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			linesCh <- scanner.Text()
		}
	}()

	return &runningSig{
		cmd:     cmd,
		linesCh: linesCh,
		stderr:  &stderrBuf,
	}
}

func (r *runningSig) waitReady(t *testing.T) {
	t.Helper()
	select {
	case line, ok := <-r.linesCh:
		if !ok || line != "READY" {
			t.Fatalf("expected READY, got %q (ok=%v)", line, ok)
		}
	case <-time.After(5 * time.Second):
		_ = r.cmd.Process.Kill()
		t.Fatal("timed out waiting for helper READY")
	}
}

func (r *runningSig) waitExit(t *testing.T) (int, []string, string) {
	t.Helper()
	var lines []string
	timeout := time.After(5 * time.Second)
Loop:
	for {
		select {
		case line, ok := <-r.linesCh:
			if !ok {
				break Loop
			}
			lines = append(lines, line)
		case <-timeout:
			_ = r.cmd.Process.Kill()
			drainTimeout := time.After(1 * time.Second)
			for {
				select {
				case _, ok := <-r.linesCh:
					if !ok {
						t.Fatalf("timed out waiting for helper stdout to close (received %d lines)", len(lines))
					}
				case <-drainTimeout:
					t.Fatalf("timed out waiting for helper stdout to close after kill (received %d lines)", len(lines))
				}
			}
		}
	}

	err := r.cmd.Wait()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			t.Fatalf("unexpected Wait error: %v", err)
		}
	}
	return code, lines, r.stderr.String()
}

func TestNormalForwardingDefaultOff(t *testing.T) {
	proc := startSigProcess(t, "trap-wait-exit", nil)
	proc.waitReady(t)

	if err := unix.Kill(proc.cmd.Process.Pid, unix.SIGTERM); err != nil {
		t.Fatalf("kill failed: %v", err)
	}

	code, lines, stderrOut := proc.waitExit(t)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderrOut)
	}
	if !reflect.DeepEqual(lines, []string{"SIG:SIGTERM"}) {
		t.Fatalf("expected single SIGTERM delivery, got %v", lines)
	}
	if strings.Contains(stderrOut, "sig:") {
		t.Fatalf("expected silent stderr by default, got %q", stderrOut)
	}
}

func TestPeriodicRedeliveryRecoversDroppedSignal(t *testing.T) {
	proc := startSigProcess(t, "drop-first-n", map[string]string{
		"SIG_HELPER_TARGET":  "SIGTERM",
		"SIG_HELPER_EXIT_ON": "3",
	}, "--redeliver-interval", "50ms")
	proc.waitReady(t)

	if err := unix.Kill(proc.cmd.Process.Pid, unix.SIGTERM); err != nil {
		t.Fatalf("kill failed: %v", err)
	}

	code, lines, stderrOut := proc.waitExit(t)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderrOut)
	}
	if len(lines) < 3 {
		t.Fatalf("expected at least 3 SIGTERMs via redelivery, got %v", lines)
	}
	for _, line := range lines {
		if line != "SIG:SIGTERM" {
			t.Fatalf("unexpected signal line %q in %v", line, lines)
		}
	}
}

func TestPeriodicRedeliveryViaEnvAndCustomSignals(t *testing.T) {
	proc := startSigProcess(t, "drop-first-n", map[string]string{
		envRedeliverInterval: "50ms",
		envRedeliverSignals:  "USR1",
		"SIG_HELPER_TARGET":  "SIGUSR1",
		"SIG_HELPER_EXIT_ON": "3",
	})
	proc.waitReady(t)

	// Send an unconfigured signal first; it must be forwarded once without redelivery.
	if err := unix.Kill(proc.cmd.Process.Pid, unix.SIGUSR2); err != nil {
		t.Fatalf("kill SIGUSR2 failed: %v", err)
	}
	time.Sleep(150 * time.Millisecond)

	// Send the configured signal; it must be redelivered until the helper reaches 3 receipts.
	if err := unix.Kill(proc.cmd.Process.Pid, unix.SIGUSR1); err != nil {
		t.Fatalf("kill SIGUSR1 failed: %v", err)
	}

	code, lines, stderrOut := proc.waitExit(t)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderrOut)
	}

	usr1Count := 0
	usr2Count := 0
	for _, line := range lines {
		switch line {
		case "SIG:SIGUSR1":
			usr1Count++
		case "SIG:SIGUSR2":
			usr2Count++
		default:
			t.Fatalf("unexpected line %q", line)
		}
	}
	if usr2Count != 1 {
		t.Fatalf("expected SIGUSR2 once without redelivery, got %d (%v)", usr2Count, lines)
	}
	if usr1Count < 3 {
		t.Fatalf("expected at least 3 SIGUSR1 receipts, got %d (%v)", usr1Count, lines)
	}
}

func TestRedeliveryDeduplication(t *testing.T) {
	proc := startSigProcess(t, "trap-wait-exit", nil, "--redeliver-interval", "120ms")
	proc.waitReady(t)

	// Send 3 rapid SIGTERMs. If timers stacked instead of resetting, 300ms would produce 9+ deliveries.
	for i := 0; i < 3; i++ {
		if err := unix.Kill(proc.cmd.Process.Pid, unix.SIGTERM); err != nil {
			t.Fatalf("kill %d failed: %v", i, err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	code, lines, stderrOut := proc.waitExit(t)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderrOut)
	}
	// Expect 3 external signals + at most 2 redeliveries over 300ms at 120ms interval (allow +1 scheduling jitter).
	if len(lines) < 4 || len(lines) > 6 {
		t.Fatalf("expected bounded signal count [4..6] with timer reset, got %d (%v)", len(lines), lines)
	}
}

func TestExitCodePropagation(t *testing.T) {
	for _, wantCode := range []int{0, 42} {
		cmd := exec.Command(sigBinaryPath, os.Args[0])
		cmd.Env = append(os.Environ(),
			"SIG_TEST_HELPER=exit-code",
			fmt.Sprintf("SIG_HELPER_EXIT_CODE=%d", wantCode),
		)
		err := cmd.Run()
		gotCode := 0
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("unexpected error: %v", err)
			}
			gotCode = exitErr.ExitCode()
		}
		if gotCode != wantCode {
			t.Fatalf("expected exit code %d, got %d", wantCode, gotCode)
		}
	}

	// Child killed by SIGTERM without catching it -> 128 + 15 = 143.
	proc := startSigProcess(t, "default-term", nil)
	proc.waitReady(t)
	if err := unix.Kill(proc.cmd.Process.Pid, unix.SIGTERM); err != nil {
		t.Fatalf("kill failed: %v", err)
	}
	code, _, stderrOut := proc.waitExit(t)
	if code != 143 {
		t.Fatalf("expected exit code 143 on SIGTERM, got %d (stderr=%q)", code, stderrOut)
	}
}

func TestChildFlagsUntouched(t *testing.T) {
	cmd := exec.Command(sigBinaryPath, os.Args[0], "-redeliver-interval=invalid", "--quiet", "--verbose")
	cmd.Env = append(os.Environ(), "SIG_TEST_HELPER=echo-args")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("unexpected error: %v\n%s", err, out)
	}
	got := strings.Fields(string(out))
	want := []string{"-redeliver-interval=invalid", "--quiet", "--verbose"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected child args %v, got %v", want, got)
	}
}

func TestVerboseLogging(t *testing.T) {
	proc := startSigProcess(t, "drop-first-n", map[string]string{
		"SIG_HELPER_TARGET":  "SIGTERM",
		"SIG_HELPER_EXIT_ON": "2",
	}, "--verbose", "--redeliver-interval", "50ms")
	proc.waitReady(t)

	if err := unix.Kill(proc.cmd.Process.Pid, unix.SIGTERM); err != nil {
		t.Fatalf("kill failed: %v", err)
	}

	code, _, stderrOut := proc.waitExit(t)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderrOut)
	}
	if !strings.Contains(stderrOut, "sig: forwarding SIGTERM to pid ") {
		t.Fatalf("expected forwarding log in stderr, got %q", stderrOut)
	}
	if !strings.Contains(stderrOut, "sig: redelivering SIGTERM to pid ") {
		t.Fatalf("expected redelivering log in stderr, got %q", stderrOut)
	}
}

func TestRunExitCodes(t *testing.T) {
	var stderr bytes.Buffer
	if code := run([]string{"--help"}, mapEnv(nil), &stderr); code != 0 {
		t.Fatalf("expected exit 0 for --help, got %d", code)
	}

	stderr.Reset()
	if code := run([]string{"--redeliver-interval=bad", "true"}, mapEnv(nil), &stderr); code != 2 {
		t.Fatalf("expected exit 2 for invalid flag, got %d", code)
	}

	stderr.Reset()
	if code := run([]string{"definitely-nonexistent-sig-test-binary"}, mapEnv(nil), &stderr); code != 127 {
		t.Fatalf("expected exit 127 for missing command, got %d", code)
	}
}

func TestSIGCHLDNotForwardedAndGrandchildReaped(t *testing.T) {
	cmd := exec.Command(os.Args[0], os.Args[0])
	cmd.Env = append(os.Environ(),
		"SIG_TEST_HELPER=subreaper-exec",
		"SIG_BINARY_PATH="+sigBinaryPath,
	)

	proc := startRunningCmd(t, cmd)

	var gotReaped, gotReady bool
	timeout := time.After(5 * time.Second)
	for !gotReady {
		select {
		case line, ok := <-proc.linesCh:
			if !ok {
				_ = cmd.Process.Kill()
				t.Fatal("helper stdout closed early")
			}
			if line == "REAPED" {
				gotReaped = true
			} else if line == "READY" {
				gotReady = true
			}
		case <-timeout:
			_ = cmd.Process.Kill()
			t.Fatal("timed out waiting for REAPED/READY")
		}
	}
	if !gotReaped {
		_ = cmd.Process.Kill()
		t.Fatal("expected REAPED before READY")
	}

	// Send SIGCHLD directly to sig and verify it is NOT forwarded to the child.
	if err := unix.Kill(cmd.Process.Pid, unix.SIGCHLD); err != nil {
		t.Fatalf("kill SIGCHLD failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := unix.Kill(cmd.Process.Pid, unix.SIGTERM); err != nil {
		t.Fatalf("kill SIGTERM failed: %v", err)
	}

	code, lines, stderrOut := proc.waitExit(t)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderrOut)
	}
	if !reflect.DeepEqual(lines, []string{"SIG:SIGTERM"}) {
		t.Fatalf("expected only SIGTERM (SIGCHLD must not be forwarded), got %v", lines)
	}
}
