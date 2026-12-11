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
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	envRedeliverInterval = "SIG_REDELIVER_INTERVAL"
	envRedeliverSignals  = "SIG_REDELIVER_SIGNALS"
	envVerbose           = "SIG_VERBOSE"
	minRedeliverInterval = 10 * time.Millisecond
)

type config struct {
	redeliverInterval time.Duration
	redeliverSignals  map[syscall.Signal]struct{}
	verbose           bool
	cmdName           string
	cmdArgs           []string
}

type tickEvent struct {
	sig syscall.Signal
	gen uint64
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stderr))
}

func parseConfig(args []string, getenv func(string) string, stderr io.Writer) (config, error) {
	fs := flag.NewFlagSet("sig", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: sig [flags] [--] <command> [args...]\n\nFlags:\n")
		fs.PrintDefaults()
		fmt.Fprintf(stderr, "\nEnvironment variables (overridden by CLI flags):\n")
		fmt.Fprintf(stderr, "  %s  interval for periodic signal redelivery (e.g. 5s)\n", envRedeliverInterval)
		fmt.Fprintf(stderr, "  %s   comma-separated signals eligible for redelivery (default SIGTERM)\n", envRedeliverSignals)
		fmt.Fprintf(stderr, "  %s            log signal forwarding and redelivery to stderr\n", envVerbose)
	}

	var intervalFlag time.Duration
	var signalsFlag string
	var verboseFlag bool

	fs.DurationVar(&intervalFlag, "redeliver-interval", 0, "interval for periodic signal redelivery (0 disables)")
	fs.StringVar(&signalsFlag, "redeliver-signals", "SIGTERM", "comma-separated signals eligible for redelivery")
	fs.BoolVar(&verboseFlag, "verbose", false, "log signal forwarding and redelivery to stderr")

	if err := fs.Parse(args); err != nil {
		return config{}, err
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	interval := intervalFlag
	if !visited["redeliver-interval"] {
		if v := getenv(envRedeliverInterval); v != "" {
			parsed, err := time.ParseDuration(v)
			if err != nil {
				return config{}, fmt.Errorf("invalid %s %q: %w", envRedeliverInterval, v, err)
			}
			interval = parsed
		}
	}
	if interval < 0 || (interval > 0 && interval < minRedeliverInterval) {
		return config{}, fmt.Errorf("redeliver-interval must be 0 or at least %s, got %s", minRedeliverInterval, interval)
	}

	rawSignals := signalsFlag
	if !visited["redeliver-signals"] {
		if v := getenv(envRedeliverSignals); v != "" {
			rawSignals = v
		}
	}
	signals, err := parseSignals(rawSignals)
	if err != nil {
		return config{}, err
	}

	verbose := verboseFlag
	if !visited["verbose"] {
		if v := getenv(envVerbose); v != "" {
			parsed, err := strconv.ParseBool(v)
			if err != nil {
				return config{}, fmt.Errorf("invalid %s %q: %w", envVerbose, v, err)
			}
			verbose = parsed
		}
	}

	rest := fs.Args()
	if len(rest) == 0 {
		return config{}, errors.New("missing command to execute")
	}

	return config{
		redeliverInterval: interval,
		redeliverSignals:  signals,
		verbose:           verbose,
		cmdName:           rest[0],
		cmdArgs:           rest[1:],
	}, nil
}

func parseSignals(raw string) (map[syscall.Signal]struct{}, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("redeliver-signals must not be empty")
	}

	parts := strings.Split(raw, ",")
	out := make(map[syscall.Signal]struct{}, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			return nil, fmt.Errorf("empty signal name in %q", raw)
		}
		name := strings.ToUpper(token)
		if !strings.HasPrefix(name, "SIG") {
			name = "SIG" + name
		}
		sig := unix.SignalNum(name)
		if sig == 0 {
			return nil, fmt.Errorf("unknown signal %q", token)
		}
		switch sig {
		case unix.SIGCHLD, unix.SIGKILL, unix.SIGSTOP:
			return nil, fmt.Errorf("signal %s cannot be redelivered", name)
		}
		out[sig] = struct{}{}
	}
	return out, nil
}

func run(args []string, getenv func(string) string, stderr io.Writer) int {
	cfg, err := parseConfig(args, getenv, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "sig: %v\n", err)
		return 2
	}

	// Subscribe before starting the child so early signals are never missed or sent to pid -1.
	sigCh := make(chan os.Signal, 64)
	chldCh := make(chan os.Signal, 1)
	signal.Notify(sigCh)
	signal.Notify(chldCh, unix.SIGCHLD)
	defer signal.Stop(sigCh)
	defer signal.Stop(chldCh)

	cmd := exec.Command(cfg.cmdName, cfg.cmdArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "sig: %v\n", err)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return 127
		}
		return 1
	}

	childPid := cmd.Process.Pid
	// Release without calling cmd.Wait so Wait4(-1, ...) is the single reaper and cannot race.
	defer cmd.Process.Release()

	tickCh := make(chan tickEvent, 32)
	done := make(chan struct{})
	defer close(done)

	timers := make(map[syscall.Signal]*time.Timer)
	defer func() {
		for _, t := range timers {
			t.Stop()
		}
	}()
	gens := make(map[syscall.Signal]uint64)

	scheduleRedeliver := func(s syscall.Signal) {
		if cfg.redeliverInterval <= 0 {
			return
		}
		if _, ok := cfg.redeliverSignals[s]; !ok {
			return
		}
		if t, exists := timers[s]; exists {
			t.Stop()
		}
		gens[s]++
		gen := gens[s]
		timers[s] = time.AfterFunc(cfg.redeliverInterval, func() {
			select {
			case tickCh <- tickEvent{sig: s, gen: gen}:
			case <-done:
			}
		})
	}

	deliver := func(s syscall.Signal, action string) error {
		if cfg.verbose {
			fmt.Fprintf(stderr, "sig: %s %s to pid %d\n", action, signalName(s), childPid)
		}
		err := unix.Kill(childPid, s)
		if err != nil && err != unix.ESRCH {
			fmt.Fprintf(stderr, "sig: failed to deliver %s to pid %d: %v\n", signalName(s), childPid, err)
		}
		return err
	}

	checkChildExited := func() (int, bool) {
		exited, status, err := reap(childPid)
		if err != nil {
			fmt.Fprintf(stderr, "sig: wait failed: %v\n", err)
			return 1, true
		}
		if exited {
			return exitCode(status), true
		}
		return 0, false
	}

	if code, done := checkChildExited(); done {
		return code
	}

	for {
		// Drain SIGCHLD with priority before forwarding or redelivering so we do not signal a reaped PID.
		select {
		case <-chldCh:
			if code, done := checkChildExited(); done {
				return code
			}
		default:
		}

		select {
		case <-chldCh:
			if code, done := checkChildExited(); done {
				return code
			}
		case osSig := <-sigCh:
			s, ok := osSig.(syscall.Signal)
			if !ok || s == unix.SIGCHLD {
				continue
			}
			if err := deliver(s, "forwarding"); err != unix.ESRCH {
				scheduleRedeliver(s)
			}
		case ev := <-tickCh:
			if ev.gen != gens[ev.sig] {
				continue
			}
			if err := deliver(ev.sig, "redelivering"); err != unix.ESRCH {
				scheduleRedeliver(ev.sig)
			}
		}
	}
}

func reap(childPid int) (bool, unix.WaitStatus, error) {
	var ws unix.WaitStatus
	var childExited bool
	var childStatus unix.WaitStatus

	for {
		wpid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		switch err {
		case unix.ECHILD:
			return childExited, childStatus, nil
		case unix.EINTR:
			continue
		case nil:
			if wpid <= 0 {
				return childExited, childStatus, nil
			}
			if wpid == childPid {
				childExited = true
				childStatus = ws
			}
		default:
			return childExited, childStatus, err
		}
	}
}

func exitCode(ws unix.WaitStatus) int {
	if ws.Exited() {
		return ws.ExitStatus()
	}
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return 1
}

func signalName(s syscall.Signal) string {
	if name := unix.SignalName(s); name != "" {
		return name
	}
	return s.String()
}
