package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// mockerBinary returns the mocker to run: -mocker-bin as given, or a fresh build of
// the mocker in this repository.
func mockerBinary(ctx context.Context, cfg *Config, runDir string) (string, error) {
	if cfg.Mocker.Bin != "" {
		if _, err := os.Stat(cfg.Mocker.Bin); err != nil {
			return "", fmt.Errorf("mocker binary: %w", err)
		}
		return cfg.Mocker.Bin, nil
	}
	dir := cfg.Mocker.Dir
	if dir == "" {
		for _, candidate := range []string{"mocker", filepath.Join("..", "mocker")} {
			if _, err := os.Stat(filepath.Join(candidate, "main.go")); err == nil {
				dir = candidate
				break
			}
		}
	}
	if dir == "" {
		return "", errors.New("mocker source not found: run from the repository root, or pass -mocker-dir or -mocker-bin")
	}
	if _, err := exec.LookPath("go"); err != nil {
		return "", errors.New("building the mocker needs Go on PATH (or pass -mocker-bin)")
	}
	out := filepath.Join(runDir, "mocker")
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	detail("building %s", dir)
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, ".")
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build in %s: %v\n%s", dir, err, output)
	}
	return out, nil
}

type mockerProc struct {
	name string
	cmd  *exec.Cmd
	log  string
	done chan struct{}
}

type mockerSet struct{ procs []*mockerProc }

// start runs one mocker and waits until it answers /health.
func (m *mockerSet) start(bin, name, bind string, port int, args []string, logDir string) error {
	addr := net.JoinHostPort(bind, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("mocker port %d is not free (%v); pick another -mocker-port", port, err)
	}
	ln.Close()

	logPath := filepath.Join(logDir, name+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("start mocker for %s: %w", name, err)
	}
	proc := &mockerProc{name: name, cmd: cmd, log: logPath, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		logFile.Close()
		close(proc.done)
	}()
	m.procs = append(m.procs, proc)

	health := "http://" + net.JoinHostPort(probeHost(bind), strconv.Itoa(port)) + "/health"
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case <-proc.done:
			return fmt.Errorf("mocker for %s exited during startup; %s says:\n%s", name, logPath, tail(logPath, 15))
		default:
		}
		if resp, err := client.Get(health); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("mocker for %s did not become healthy on %s; see %s", name, health, logPath)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// stopAll interrupts every mocker, killing any that has not exited after 3s.
func (m *mockerSet) stopAll() {
	for _, p := range m.procs {
		select {
		case <-p.done:
			continue
		default:
		}
		if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
			_ = p.cmd.Process.Kill()
		}
	}
	for _, p := range m.procs {
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	}
}

func tail(path string, lines int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	all := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}
